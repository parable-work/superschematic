#!/usr/bin/env python3
"""Tests for bump_version.py.

  python3 -m unittest discover -s scripts -p 'test_*.py'

Each test copies every version site into a temporary directory and points
the script at it, so the checkout is never written.

Python 3.9+, standard library only.
"""
import contextlib
import io
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bump_version  # noqa: E402

# The checkout, before a test points the script at its copy.
CHECKOUT = bump_version.ROOT

# A go.mod line that requires a module of this repository.
SIBLING_REQUIRE = re.compile(r"^\t(" + re.escape(bump_version.GO_MODULE) + r"(?:/\S+)?) v", re.M)

UV_LOCK = Path("runtime", "schema", "python", "uv.lock")
PYPROJECT = Path("runtime", "schema", "python", "pyproject.toml")

# The lockfile entry for the runtime itself. The lockfile carries other
# packages at the same version (superscalar is 0.1.0), which must not move.
UV_LOCK_ENTRY = re.compile(r'(\[\[package\]\]\nname = "superschematic-schema-runtime"\nversion = ")([^"]+)(")')

class BumpVersionTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        rels = {path.relative_to(bump_version.ROOT) for path, _, _ in bump_version.sites()}
        for rel in rels | {UV_LOCK}:
            (self.root / rel).parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(bump_version.ROOT / rel, self.root / rel)
        patcher = mock.patch.object(bump_version, "ROOT", self.root)
        patcher.start()
        self.addCleanup(patcher.stop)

    def read(self, rel: Path) -> str:
        return (self.root / rel).read_text(encoding="utf-8")

    def lock_version(self) -> str:
        found = UV_LOCK_ENTRY.findall(self.read(UV_LOCK))
        self.assertEqual(len(found), 1, "one superschematic-schema-runtime entry in uv.lock")
        return found[0][1]

    def test_the_copy_agrees(self):
        version = bump_version.check()
        self.assertEqual(self.lock_version(), bump_version.pep440(version))

    def test_check_refuses_a_stale_uv_lock(self):
        version = bump_version.current_version()
        text, n = UV_LOCK_ENTRY.subn(r"\g<1>99.0.0\g<3>", self.read(UV_LOCK))
        self.assertEqual(n, 1)
        (self.root / UV_LOCK).write_text(text, encoding="utf-8")
        with self.assertRaises(bump_version.VersionError) as caught:
            bump_version.check()
        self.assertIn(f"{UV_LOCK}: 99.0.0 (want {bump_version.pep440(version)})", str(caught.exception))

    def test_set_writes_the_uv_lock_in_pep440_form(self):
        before = self.read(UV_LOCK).splitlines()
        with contextlib.redirect_stdout(io.StringIO()):
            status = bump_version.main(["set", "1.2.3-beta.4"])
        self.assertEqual(status, 0)
        self.assertEqual(self.lock_version(), "1.2.3b4")
        self.assertIn('\nversion = "1.2.3b4"\n', self.read(PYPROJECT))
        # Only the runtime's own version line moves.
        after = self.read(UV_LOCK).splitlines()
        self.assertEqual(len(before), len(after))
        changed = [a for b, a in zip(before, after) if b != a]
        self.assertEqual(changed, ['version = "1.2.3b4"'])
        self.assertIn(
            'DefaultSidecarImage = "ghcr.io/parable-work/superschematic-net-tailscale:v1.2.3-beta.4"',
            self.read(Path("extensions", "tailscale", "tailscale.go")),
        )
        self.assertEqual(bump_version.check(expect="1.2.3-beta.4"), "1.2.3-beta.4")

    def test_every_go_module_is_tagged_and_requires_its_siblings_at_the_version(self):
        # Every module outside the examples and test data is one go-module-tag.yml
        # tags, and each of its requires of another module of this repository is
        # a version site, so a release moves them all.
        listed = subprocess.run(
            ["git", "ls-files", "*go.mod"], cwd=CHECKOUT, capture_output=True, text=True, check=True
        ).stdout.split()
        modules = sorted(
            "" if str(Path(path).parent) == "." else str(Path(path).parent)
            for path in listed
            if not {"examples", "testdata"} & set(Path(path).parts)
        )
        self.assertEqual(sorted(bump_version.GO_MODULES), modules)

        # Make expands its list from the same file as the release tags.
        # Skip the link flags here, since the archives need not exist.
        make = subprocess.check_output(
            ["make", "-n", "go-lint", "CGO_LDFLAGS="], cwd=CHECKOUT, text=True
        )
        directories = [module or "." for module in modules]
        self.assertCountEqual(re.search(r"for m in (.*?); do", make).group(1).split(), directories)

        # The root and the three modules with native archives have their
        # own lint steps. The remaining modules run in the modules shard.
        shard = subprocess.check_output(
            ["scripts/go-test-shard.sh", "--modules"], cwd=CHECKOUT, text=True
        ).split()
        self.assertCountEqual(
            shard + [".", "runtime/versiongraph/go", "runtime/rules/go", "runtime/rules-handler/go"],
            directories,
        )
        ci = (CHECKOUT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
        individual = re.findall(
            r"uses: golangci/golangci-lint-action@[^\n]+\n(?:        .+\n)*?          working-directory: (\S+)",
            ci,
        )
        self.assertIn('modules="$(scripts/go-test-shard.sh --modules)"', ci)
        self.assertIn('(cd "$module" && golangci-lint run ./...)', ci)
        self.assertCountEqual(individual + shard, directories)

        patterns = {}
        for path, site_patterns, _ in bump_version.sites():
            patterns.setdefault(path.relative_to(self.root), set()).update(p for p, _ in site_patterns)
        for module in bump_version.GO_MODULES:
            gomod = Path(module, "go.mod")
            for sibling in SIBLING_REQUIRE.findall((CHECKOUT / gomod).read_text(encoding="utf-8")):
                self.assertIn(
                    bump_version.go_require_pattern(sibling),
                    patterns.get(gomod, set()),
                    f"{gomod} requires {sibling}, which bump_version.py does not set",
                )


class ToolchainTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.files = {
            "tools.env": "GO_VERSION=1.25.1\nRUST_VERSION=1.93.2\n",
            "internal/toolsenv/toolsenv.go": 'const GoVersion = "1.24.0"\nconst RustVersion = "1.92.0"\n',
            "cmd/superschematic-net-tailscale/Dockerfile": (
                "ARG GO_VERSION=1.24.0\nFROM golang:${GO_VERSION}-bookworm AS build\nARG VERSION=1.24.0\n"
            ),
            "runtime/tasks-runner/rust/Dockerfile": "FROM rust:1.92.0-bookworm AS builder\n",
            "go.mod": "go 1.24.0 // minimum\nrequire example.org/lib v1.24.0\n",
            "examples/tool/go.mod": "go 1.24.0\n",
            "runtime/Cargo.toml": '[workspace.package]\nversion = "1.92.0"\nrust-version = "1.92.0" # pinned\n',
            "runtime/member/Cargo.toml": "[package]\nrust-version.workspace = true\n",
            "examples/demo/Cargo.toml": '[package]\nname = "demo"\n',
            "runtime/patches/vendor/Cargo.toml": '[package]\nrust-version = "1.92.0"\n',
            "testdata/golden/go.mod": "go 1.24.0\n",
        }
        for name, text in self.files.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text, encoding="utf-8")
        manifests = [Path(name) for name in self.files if Path(name).name in ("Cargo.toml", "go.mod")]
        for patcher in (mock.patch.object(bump_version, "ROOT", self.root),
                        mock.patch.object(bump_version, "tracked_manifests", return_value=manifests)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_check_and_sync_only_toolchain_sites(self):
        with self.assertRaises(bump_version.VersionError) as caught:
            bump_version.check_toolchains()
        changes = {
            "internal/toolsenv/toolsenv.go": 'const GoVersion = "1.25.1"\nconst RustVersion = "1.93.2"\n',
            "cmd/superschematic-net-tailscale/Dockerfile": (
                "ARG GO_VERSION=1.25.1\nFROM golang:${GO_VERSION}-bookworm AS build\nARG VERSION=1.24.0\n"
            ),
            "runtime/tasks-runner/rust/Dockerfile": "FROM rust:1.93.2-bookworm AS builder\n",
            "go.mod": "go 1.25.1 // minimum\nrequire example.org/lib v1.24.0\n",
            "examples/tool/go.mod": "go 1.25.1\n",
            "runtime/Cargo.toml": '[workspace.package]\nversion = "1.92.0"\nrust-version = "1.93.2" # pinned\n',
        }
        for name in changes:
            self.assertIn(f"{name}:", str(caught.exception))
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(bump_version.main(["sync-toolchains"]), 0)
        bump_version.check_toolchains()
        for name, expected in (self.files | changes).items():
            self.assertEqual((self.root / name).read_text(encoding="utf-8"), expected, name)

    def test_unknown_sites_stop_sync_before_any_write(self):
        cases = {
            "tools.env": "GO_VERSION=1.25.1\nRUST_VERSION=nightly\n",
            "go.mod": "module example.org/demo\n",
            "runtime/Cargo.toml": '[dependencies]\nrust-version = "1.92.0"\n',
            "runtime/member/Cargo.toml": "[package]\nrust-version.workspace = false\n",
            "cmd/superschematic-net-tailscale/Dockerfile": "ARG GO_VERSION=1.24.0\nFROM golang:1.24.0\n",
            "runtime/tasks-runner/rust/Dockerfile": "FROM rust:latest\n",
        }
        for name, text in cases.items():
            with self.subTest(name=name):
                path = self.root / name
                path.write_text(text, encoding="utf-8")
                with self.assertRaises(bump_version.VersionError) as caught:
                    bump_version.check_toolchains(sync=True)
                self.assertIn(name, str(caught.exception))
                path.write_text(self.files[name], encoding="utf-8")
                for site, expected in self.files.items():
                    self.assertEqual((self.root / site).read_text(encoding="utf-8"), expected, site)


if __name__ == "__main__":
    unittest.main()
