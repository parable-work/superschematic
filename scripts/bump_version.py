#!/usr/bin/env python3
"""One version for the whole repository: set it, check it, read it.

The npm packages, the PyPI distributions, the crates and the Go modules share
one SemVer version (CONTRIBUTING.md, "Releases"). versions.env holds it and
this script is the only thing that writes it or the sites below. It edits the
files in place with anchored regular expressions so comments and formatting
survive, and it refuses to continue if any site matched a different number of
times than expected.

  bump_version.py current                 print the version (versions.env)
  bump_version.py set <version>           write <version> everywhere
  bump_version.py check [--expect <v>]    every site agrees (and equals <v>)
  bump_version.py sync-toolchains        copy tools.env Go and Rust pins to the
                                          CLI, manifests and Dockerfiles
  bump_version.py pep440 <version>        the PEP 440 form of a SemVer version
  bump_version.py go-modules              print the Go module tag prefixes, one
                                          per line ("" for the root module)

Version sites (relative to the repository root):
  versions.env                        VERSION=
  packages/{api,db,memory-store,schema,schema-config,stack,tasks}/package.json
                                      version
  packages/bun.lock                   the six workspace entries
  ir/typescript/package.json          version
  runtime/schema/typescript/package.json
                                      version
  runtime/http/typescript/package.json
                                      version
  runtime/versiongraph/typescript/package.json
                                      version
  runtime/rules/typescript/package.json
                                      version
  runtime/schema/python/pyproject.toml
                                      [project] version, in PEP 440 form
  runtime/schema/python/uv.lock       the superschematic-schema-runtime package,
                                      in PEP 440 form
  runtime/versiongraph/python/pyproject.toml
                                      [project] version, in PEP 440 form
  runtime/versiongraph/python/uv.lock the superschematic-versiongraph package,
                                      in PEP 440 form
  runtime/versiongraph/python/Cargo.toml
                                      [package] version
  runtime/versiongraph/python/Cargo.lock
                                      the superschematic-versiongraph-python
                                      package and the superschematic-versiongraph
                                      core it builds on
  runtime/http/rust/Cargo.toml        [package] version and the
                                      superschematic-schema-runtime requirement
  runtime/http/rust/Cargo.lock        the superschematic-http-runtime package
                                      and the schema runtime it builds on
  runtime/dataplane/rust/Cargo.toml   [package] version and the
                                      superschematic-schema-runtime requirement
  runtime/dataplane/rust/Cargo.lock   the superschematic-dataplane-jit package
                                      and the schema runtime it builds on
  examples/acme-shop/rust/Cargo.lock  the superschematic-schema-runtime package
  examples/acme-shop/rust-server/Cargo.lock
                                      the superschematic-http-runtime and
                                      superschematic-schema-runtime packages
  examples/acme-shop/topcoat/Cargo.lock
                                      the superschematic-http-runtime and
                                      superschematic-schema-runtime packages
  runtime/migrate/rust/Cargo.toml     [package] version
  runtime/migrate/rust/Cargo.lock     the superschematic-migrate package
  runtime/schema/rust/Cargo.toml      [package] version
  runtime/schema/rust/Cargo.lock      the superschematic-schema-runtime package
  runtime/tasks/rust/Cargo.toml       [package] version
  runtime/tasks/rust/Cargo.lock       the superschematic-tasks package
  runtime/tasks-runner/rust/Cargo.toml
                                      [package] version and the
                                      superschematic-tasks requirement
  runtime/tasks-runner/rust/Cargo.lock
                                      the superschematic-tasks-runner,
                                      superschematic-tasks,
                                      superschematic-http-runtime and
                                      superschematic-schema-runtime packages
  runtime/versiongraph/rust/Cargo.toml
                                      [package] version
  runtime/versiongraph/rust/Cargo.lock
                                      the superschematic-versiongraph package
  runtime/versiongraph/rust-engine/Cargo.toml
                                      [package] version
  runtime/versiongraph/rust-engine/Cargo.lock
                                      the superschematic-versiongraph-engine
                                      package and the superschematic-versiongraph
                                      core it builds on
  go.mod                              require .../superschematic/ir vX.Y.Z
  runtime/schema/go/go.mod            require .../superschematic/ir vX.Y.Z
  runtime/http/go/go.mod              require .../runtime/schema/go vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  examples/acme-schematic/go.mod      require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/gcp/go.mod               require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/cloudflare/go.mod        require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/tailscale/go.mod         require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/embedded/go.mod          require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/kubernetes/go.mod        require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/resolvers/go.mod         require .../superschematic vX.Y.Z and
                                      .../superschematic/ir vX.Y.Z
  extensions/pulumi/go.mod            require .../superschematic vX.Y.Z,
                                      .../superschematic/ir vX.Y.Z,
                                      .../extensions/gcp vX.Y.Z and
                                      .../extensions/cloudflare vX.Y.Z (its
                                      tests')
  cmd/superschematic/go.mod           require .../superschematic vX.Y.Z,
                                      .../superschematic/ir vX.Y.Z,
                                      .../extensions/gcp vX.Y.Z,
                                      .../extensions/cloudflare vX.Y.Z,
                                      .../extensions/tailscale vX.Y.Z,
                                      .../extensions/embedded vX.Y.Z,
                                      .../extensions/resolvers vX.Y.Z and
                                      .../extensions/pulumi vX.Y.Z
  extensions/topcoat/go.mod           require .../superschematic vX.Y.Z,
                                      .../superschematic/ir vX.Y.Z,
                                      .../cmd/superschematic vX.Y.Z (the
                                      official extensions its binary links),
                                      .../extensions/gcp vX.Y.Z,
                                      .../extensions/cloudflare vX.Y.Z,
                                      .../extensions/tailscale vX.Y.Z,
                                      .../extensions/embedded vX.Y.Z,
                                      .../extensions/resolvers vX.Y.Z and
                                      .../extensions/pulumi vX.Y.Z
  extensions/tailscale/tailscale.go   DefaultSidecarImage tag vX.Y.Z

The Go requires carry the release version so a consumer at a tag resolves
the sibling modules from their own tags (ir/vX.Y.Z and so on, all cut on the
same commit by go-module-tag.yml); the `replace` lines next to them keep
local builds on the checkout. Every module that requires the root module
or ir is a site: the root requires ir at the release version, so a module
left at 0.0.0 is a go.mod that `go build -mod=readonly` refuses to update.
0.0.0 is the unreleased version.

The `replace` lines stay in a release, and `go install <package>@vX.Y.Z`
refuses a command whose module carries any, as cmd/superschematic does.
runtime/migrate/go carries none, so superschematic-migrate installs that
way; runtime/http/go carries them, so superschematic-identity does not.
The installed binary, and superschematic-topcoat beside it (D78), whose
extensions/topcoat module carries replaces too, are downloaded from the
release (release.yml builds both against the release's archives) or built
from a checkout.

Pre-releases: SemVer `-alpha.N`, `-beta.N` and `-rc.N` map to PEP 440 `aN`,
`bN` and `rcN`. Other pre-release identifiers and build metadata are rejected
because PyPI could not carry them.

Python 3.9+, standard library only.
"""
import argparse
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
GO_MODULE = "github.com/parable-work/superschematic"

NPM_WORKSPACE_PACKAGES = ["api", "db", "memory-store", "schema", "schema-config", "stack", "tasks"]

# Directory of every Go module, in dependency order. The tag for a module in a
# subdirectory is the directory followed by /vX.Y.Z; the root module's is
# vX.Y.Z. cmd/superschematic, the installed binary, links the core and the
# official extensions, so it comes after them, and extensions/topcoat, whose
# binary links the official extensions from cmd/superschematic's list
# (D78), last.
GO_MODULES = [
    "" if module == "." else module
    for module in (ROOT / "scripts/go-modules.txt").read_text(encoding="utf-8").split()
]

SEMVER = re.compile(
    r"^(?P<core>0|[1-9]\d*)\.(?P<minor>0|[1-9]\d*)\.(?P<patch>0|[1-9]\d*)"
    r"(?:-(?P<pre>(?:alpha|beta|rc)\.(?:0|[1-9]\d*)))?$"
)


class VersionError(Exception):
    pass


def validate(version: str) -> str:
    if version.startswith("v"):
        raise VersionError(f"give the version without the leading v: {version}")
    if not SEMVER.match(version):
        raise VersionError(
            f"not a supported SemVer version: {version} "
            "(X.Y.Z, optionally -alpha.N, -beta.N or -rc.N)"
        )
    return version


def is_prerelease(version: str) -> bool:
    return "-" in validate(version)


def pep440(version: str) -> str:
    m = SEMVER.match(validate(version))
    base = "{}.{}.{}".format(m.group("core"), m.group("minor"), m.group("patch"))
    pre = m.group("pre")
    if pre is None:
        return base
    label, number = pre.split(".")
    return base + {"alpha": "a", "beta": "b", "rc": "rc"}[label] + number


# --- sites -------------------------------------------------------------------
#
# Each site is (path, list of (pattern, expected_count), form). Patterns
# capture the text around the version in groups 1 and 3 (quotes included) and
# the bare version itself in group 2. `format_version` picks the SemVer or
# PEP 440 spelling per file; go.mod carries the SemVer after a literal v that
# is part of group 1.

V = r"([^\"\s]+)"


def go_require_pattern(module: str) -> str:
    return r"(\n\t" + re.escape(module) + r" v)" + V + r"((?: // indirect)?\n)"


def sites():
    out = []
    out.append((ROOT / "versions.env", [(r"(^VERSION=)([^\n]+)(\n)", 1)], "semver"))
    for pkg in NPM_WORKSPACE_PACKAGES:
        out.append(
            (
                ROOT / "packages" / pkg / "package.json",
                [(r'(\n  "version": ")' + V + r'(",)', 1)],
                "semver",
            )
        )
    out.append(
        (
            ROOT / "packages" / "bun.lock",
            [
                (
                    r'(\n      "name": "@superschematic/' + re.escape(pkg) + r'",\n      "version": ")' + V + r'(",)',
                    1,
                )
                for pkg in NPM_WORKSPACE_PACKAGES
            ],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "ir" / "typescript" / "package.json",
            [(r'(\n  "version": ")' + V + r'(",)', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "schema" / "typescript" / "package.json",
            [(r'(\n  "version": ")' + V + r'(",)', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "http" / "typescript" / "package.json",
            [(r'(\n  "version": ")' + V + r'(",)', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "typescript" / "package.json",
            [(r'(\n  "version": ")' + V + r'(",)', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "rules" / "typescript" / "package.json",
            [(r'(\n  "version": ")' + V + r'(",)', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "schema" / "python" / "pyproject.toml",
            [(r'(\[project\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1)],
            "pep440",
        )
    )
    # uv records the editable package's own version in the lockfile, in the
    # spelling pep440() gives, and `uv sync` rewrites it to the pyproject's:
    # a lockfile left behind is a dirty tree after `make setup`.
    out.append(
        (
            ROOT / "runtime" / "schema" / "python" / "uv.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1)],
            "pep440",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "python" / "pyproject.toml",
            [(r'(\[project\]\nname = "superschematic-versiongraph"\nversion = ")' + V + r'(")', 1)],
            "pep440",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "python" / "uv.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-versiongraph"\nversion = ")' + V + r'(")', 1)],
            "pep440",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "python" / "Cargo.toml",
            [(r'(\[package\]\nname = "superschematic-versiongraph-python"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    # The binding's lockfile records the core's version too, since the core
    # is a path dependency: a lockfile left behind is one cargo rewrites.
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "python" / "Cargo.lock",
            [
                (r'(\[\[package\]\]\nname = "superschematic-versiongraph-python"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-versiongraph"\nversion = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    # The http runtime depends on the schema runtime by path and by the
    # release version, which cargo publish needs; its lockfile records the
    # schema runtime's version too.
    out.append(
        (
            ROOT / "runtime" / "http" / "rust" / "Cargo.toml",
            [
                (r'(\[package\]\nname = "superschematic-http-runtime"\nversion = ")' + V + r'(")', 1),
                (r'(^superschematic-schema-runtime = \{ version = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "http" / "rust" / "Cargo.lock",
            [
                (r'(\[\[package\]\]\nname = "superschematic-http-runtime"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "dataplane" / "rust" / "Cargo.toml",
            [
                (r'(\[package\]\nname = "superschematic-dataplane-jit"\nversion = ")' + V + r'(")', 1),
                (r'(^superschematic-schema-runtime = \{ version = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "dataplane" / "rust" / "Cargo.lock",
            [
                (r'(\[\[package\]\]\nname = "superschematic-dataplane-jit"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    # examples/acme-shop's Rust client and server reach the runtimes by path
    # through the generated crates, and check.sh builds them --locked, so
    # their lockfiles record the runtimes' versions too.
    out.append(
        (
            ROOT / "examples" / "acme-shop" / "rust" / "Cargo.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    for app in ("rust-server", "topcoat"):
        out.append(
            (
                ROOT / "examples" / "acme-shop" / app / "Cargo.lock",
                [
                    (r'(\[\[package\]\]\nname = "superschematic-http-runtime"\nversion = ")' + V + r'(")', 1),
                    (r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1),
                ],
                "semver",
            )
        )
    out.append(
        (
            ROOT / "runtime" / "schema" / "rust" / "Cargo.toml",
            [(r'(\[package\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "schema" / "rust" / "Cargo.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "tasks" / "rust" / "Cargo.toml",
            [(r'(\[package\]\nname = "superschematic-tasks"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "tasks" / "rust" / "Cargo.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-tasks"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "tasks-runner" / "rust" / "Cargo.toml",
            [
                (r'(\[package\]\nname = "superschematic-tasks-runner"\nversion = ")' + V + r'(")', 1),
                (r'(^superschematic-tasks = \{ version = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "tasks-runner" / "rust" / "Cargo.lock",
            [
                (r'(\[\[package\]\]\nname = "superschematic-tasks-runner"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-tasks"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-http-runtime"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    # The migration runner an embedded environment's binary carries (D116):
    # the release version, in its manifest and its lockfile.
    out.append(
        (
            ROOT / "runtime" / "migrate" / "rust" / "Cargo.toml",
            [(r'(\[package\]\nname = "superschematic-migrate"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "migrate" / "rust" / "Cargo.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-migrate"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "rust" / "Cargo.toml",
            [(r'(\[package\]\nname = "superschematic-versiongraph"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "rust" / "Cargo.lock",
            [(r'(\[\[package\]\]\nname = "superschematic-versiongraph"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "rust-engine" / "Cargo.toml",
            [(r'(\[package\]\nname = "superschematic-versiongraph-engine"\nversion = ")' + V + r'(")', 1)],
            "semver",
        )
    )
    # The engine's lockfile records the core's version too, as the
    # binding's does.
    out.append(
        (
            ROOT / "runtime" / "versiongraph" / "rust-engine" / "Cargo.lock",
            [
                (r'(\[\[package\]\]\nname = "superschematic-versiongraph-engine"\nversion = ")' + V + r'(")', 1),
                (r'(\[\[package\]\]\nname = "superschematic-versiongraph"\nversion = ")' + V + r'(")', 1),
            ],
            "semver",
        )
    )
    out.append((ROOT / "go.mod", [(go_require_pattern(GO_MODULE + "/ir"), 1)], "gomod"))
    out.append(
        (
            ROOT / "runtime" / "schema" / "go" / "go.mod",
            [(go_require_pattern(GO_MODULE + "/ir"), 1)],
            "gomod",
        )
    )
    out.append(
        (
            ROOT / "runtime" / "http" / "go" / "go.mod",
            [
                (go_require_pattern(GO_MODULE + "/runtime/schema/go"), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
            ],
            "gomod",
        )
    )
    # The example requires the core at the release version too: the root
    # module requires ir at that version, so an example left behind is a
    # go.mod that `go build -mod=readonly` refuses to update.
    out.append(
        (
            ROOT / "examples" / "acme-schematic" / "go.mod",
            [
                (go_require_pattern(GO_MODULE), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
            ],
            "gomod",
        )
    )
    # The extension modules and the installed binary, for the same reason,
    # and because each is tagged: a consumer at a tag resolves its siblings
    # from theirs.
    for ext in ("gcp", "cloudflare", "tailscale", "embedded", "resolvers", "keyauth", "lake", "oidc", "kubernetes"):
        out.append(
            (
                ROOT / "extensions" / ext / "go.mod",
                [
                    (go_require_pattern(GO_MODULE), 1),
                    (go_require_pattern(GO_MODULE + "/ir"), 1),
                ],
                "gomod",
            )
        )
    out.append(
        (
            ROOT / "extensions" / "gke" / "go.mod",
            [
                (go_require_pattern(GO_MODULE), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/gcp"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/kubernetes"), 1),
            ],
            "gomod",
        )
    )
    out.append(
        (
            ROOT / "extensions" / "workerd" / "go.mod",
            [
                (go_require_pattern(GO_MODULE), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/kubernetes"), 1),
            ],
            "gomod",
        )
    )
    out.append(
        (
            ROOT / "extensions" / "pulumi" / "go.mod",
            [
                (go_require_pattern(GO_MODULE), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/gcp"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/cloudflare"), 1),
            ],
            "gomod",
        )
    )
    out.append(
        (
            ROOT / "cmd" / "superschematic" / "go.mod",
            [
                (go_require_pattern(GO_MODULE), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/gcp"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/gke"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/cloudflare"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/tailscale"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/embedded"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/resolvers"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/keyauth"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/lake"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/oidc"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/kubernetes"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/workerd"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/pulumi"), 1),
            ],
            "gomod",
        )
    )
    # extensions/topcoat requires the installed binary's module, whose
    # official list superschematic-topcoat links (D78), and through it the
    # official extensions.
    out.append(
        (
            ROOT / "extensions" / "topcoat" / "go.mod",
            [
                (go_require_pattern(GO_MODULE), 1),
                (go_require_pattern(GO_MODULE + "/ir"), 1),
                (go_require_pattern(GO_MODULE + "/cmd/superschematic"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/gcp"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/gke"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/cloudflare"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/tailscale"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/embedded"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/resolvers"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/keyauth"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/lake"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/oidc"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/kubernetes"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/workerd"), 1),
                (go_require_pattern(GO_MODULE + "/extensions/pulumi"), 1),
            ],
            "gomod",
        )
    )
    # The Tailscale zero-VM companion image tag tracks the release version
    # published to GHCR by release.yml's publish-container job.
    out.append(
        (
            ROOT / "extensions" / "tailscale" / "tailscale.go",
            [(r'(\tDefaultSidecarImage = "ghcr\.io/parable-work/superschematic-net-tailscale:v)' + V + r'(")', 1)],
            "semver",
        )
    )
    return out


def tracked_manifests():
    tracked = subprocess.run(
        ["git", "ls-files", "-z", "*go.mod", "*Cargo.toml"], cwd=ROOT,
        check=True, capture_output=True, text=True,
    ).stdout.split("\0")
    return [Path(name) for name in tracked if name]


def toolchain_sites():
    """Use the release site format, with a tools.env key in place of the form.

    Generated golden files, vendored code and test fixtures are not inputs.
    Cargo workspace members inherit the pin from their workspace manifest.
    """
    pin = r"([0-9]+\.[0-9]+(?:\.[0-9]+)?)"
    constants = ROOT / "internal/toolsenv/toolsenv.go"
    for language in ("Go", "Rust"):
        pattern = rf'(^const {language}Version = "){pin}("$)'
        yield constants, [(pattern, 1)], language.upper() + "_VERSION"

    # Only these two handwritten image builds pin toolchains. Check the
    # Go builder actually consumes the ARG, leaving release ARGs alone.
    go_image = ROOT / "cmd/superschematic-net-tailscale/Dockerfile"
    go_arg = rf"(^ARG GO_VERSION=){pin}($)"
    if not re.search(r"^FROM (?:--platform=\S+ )?golang:\$\{GO_VERSION\}(?:-|\s|$)",
                     go_image.read_text(encoding="utf-8"), re.M):
        raise VersionError(f"{go_image.relative_to(ROOT)}: expected golang image tagged with GO_VERSION")
    yield go_image, [(go_arg, 1)], "GO_VERSION"
    rust_image = ROOT / "runtime/tasks-runner/rust/Dockerfile"
    rust_from = rf"(^FROM (?:--platform=\S+ )?rust:){pin}((?:-\S+)?(?:[ \t]+.*)?$)"
    yield rust_image, [(rust_from, 1)], "RUST_VERSION"

    workspaces = set()
    inherited = []
    for rel in tracked_manifests():
        if {"testdata", "patches", "third_party"} & set(rel.parts):
            continue
        path = ROOT / rel
        if rel.name == "go.mod":
            yield path, [(rf"(^[ \t]*go[ \t]+){pin}([ \t]*(?://.*)?$)", 1)], "GO_VERSION"
        elif rel.name == "Cargo.toml":
            # Only a package field is a site, never a dependency or metadata.
            section = ""
            declarations = []
            for line in path.read_text(encoding="utf-8").splitlines():
                line = line.partition("#")[0].strip()
                if line.startswith("["):
                    section = line
                if re.match(r"^rust-version\b", line):
                    declarations.append((section, line))
            # Some examples intentionally omit a minimum Rust version.
            if rel.parts[0] == "examples" and not declarations:
                continue
            if len(declarations) != 1 or declarations[0][0] not in ("[package]", "[workspace.package]"):
                raise VersionError(f"{rel}: expected one package rust-version")
            section, line = declarations[0]
            if section == "[workspace.package]":
                workspaces.add(rel.parent)
            elif re.fullmatch(r"rust-version\.workspace\s*=\s*true", line):
                inherited.append(rel)
                continue
            yield path, [(rf'(^[ \t]*rust-version[ \t]*=[ \t]*"){pin}("[ \t]*(?:#.*)?$)', 1)], "RUST_VERSION"

    for rel in inherited:
        if not workspaces.intersection(rel.parents):
            raise VersionError(f"{rel}: no workspace rust-version to inherit")


def format_version(version: str, form: str) -> str:
    if form == "pep440":
        return pep440(version)
    return version


def read_sites(table):
    """Yield (path, form, found_version) for every version occurrence."""
    for path, patterns, form in table:
        text = path.read_text(encoding="utf-8")
        for pattern, expected in patterns:
            found = re.findall(pattern, text, flags=re.M)
            if len(found) != expected:
                raise VersionError(
                    f"{path.relative_to(ROOT)}: expected {expected} match(es) for "
                    f"{pattern!r}, found {len(found)}"
                )
            for _, version, _ in found:
                yield path, form, version


def current_version() -> str:
    text = (ROOT / "versions.env").read_text(encoding="utf-8")
    m = re.search(r"^VERSION=([^\n]+)$", text, flags=re.M)
    if m is None:
        raise VersionError("versions.env has no VERSION= line")
    return validate(m.group(1))


def check(expect=None) -> str:
    version = current_version()
    if expect is not None and version != validate(expect):
        raise VersionError(f"versions.env is {version}, expected {expect}")
    problems = []
    for path, form, found in read_sites(sites()):
        want = format_version(version, form)
        if found != want:
            problems.append(f"{path.relative_to(ROOT)}: {found} (want {want})")
    if problems:
        raise VersionError("version sites disagree:\n  " + "\n  ".join(problems))
    return version


def write_sites(table, version_for) -> None:
    for path, patterns, form in table:
        original = path.read_text(encoding="utf-8")
        text = original
        want = version_for(form)
        for pattern, expected in patterns:
            text, n = re.subn(pattern, lambda m: m.group(1) + want + m.group(3), text, flags=re.M)
            if n != expected:
                raise VersionError(
                    f"{path.relative_to(ROOT)}: expected {expected} match(es) for "
                    f"{pattern!r}, found {n}"
                )
        if text != original:
            path.write_text(text, encoding="utf-8")


def check_toolchains(*, sync=False) -> None:
    env = (ROOT / "tools.env").read_text(encoding="utf-8")
    pins = {}
    for key in ("GO_VERSION", "RUST_VERSION"):
        values = re.findall(rf"^{key}=(.*)$", env, flags=re.M)
        if len(values) != 1 or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", values[0]):
            raise VersionError(f"tools.env: expected one {key}=major.minor.patch")
        pins[key] = values[0]

    # Validate every site before writing any, even on a toolchain bump.
    table = list(toolchain_sites())
    problems = [
        f"{path.relative_to(ROOT)}: {found} (want {key}={pins[key]})"
        for path, key, found in read_sites(table) if found != pins[key]
    ]
    if sync:
        write_sites(table, pins.__getitem__)
    elif problems:
        raise VersionError("toolchain pins disagree (run sync-toolchains):\n  " + "\n  ".join(problems))


# --- commands ----------------------------------------------------------------


def cmd_current(_args) -> int:
    print(current_version())
    return 0


def cmd_set(args) -> int:
    version = validate(args.version)
    before = current_version()
    check()
    write_sites(sites(), lambda form: format_version(version, form))
    check(expect=version)
    print(f"version {before} -> {version} (PyPI {pep440(version)})")
    return 0


def cmd_sync_toolchains(_args) -> int:
    check_toolchains(sync=True)
    print("Go and Rust toolchain pins synced from tools.env")
    return 0


def cmd_check(args) -> int:
    version = check(expect=args.expect)
    check_toolchains()
    print(f"version sites agree: {version} (PyPI {pep440(version)})")
    return 0


def cmd_pep440(args) -> int:
    print(pep440(args.version))
    return 0


def cmd_go_modules(_args) -> int:
    for module in GO_MODULES:
        print(module)
    return 0


def main(argv) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("current").set_defaults(func=cmd_current)
    p = sub.add_parser("set")
    p.add_argument("version")
    p.set_defaults(func=cmd_set)
    sub.add_parser("sync-toolchains").set_defaults(func=cmd_sync_toolchains)
    p = sub.add_parser("check")
    p.add_argument("--expect")
    p.set_defaults(func=cmd_check)
    p = sub.add_parser("pep440")
    p.add_argument("version")
    p.set_defaults(func=cmd_pep440)
    sub.add_parser("go-modules").set_defaults(func=cmd_go_modules)
    args = parser.parse_args(argv)
    try:
        return args.func(args)
    except VersionError as err:
        print(f"error: {err}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
