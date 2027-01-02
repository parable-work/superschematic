"""Exercise the build entry points without a real toolchain or network."""

from __future__ import annotations

import hashlib
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class BuildScriptsTest(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory(prefix="build with spaces ")
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.scripts = self.root / "scripts"
        self.scripts.mkdir()
        (self.root / "tools.env").write_text("RUST_VERSION=1.2.3\n")
        self.env = dict(os.environ, PATH=f"{self.scripts}:{os.environ['PATH']}", TMPDIR=str(self.root))

    def command(self, *args, success=True) -> str:
        result = subprocess.run(args, cwd=self.root, env=self.env, text=True, capture_output=True)
        self.assertEqual(result.returncode == 0, success, result.stderr)
        return result.stdout

    def tool(self, name: str, body: str) -> None:
        path = self.scripts / name
        path.write_text(body)
        path.chmod(0o755)

    def test_go_flags_only_for_go_targets(self) -> None:
        shutil.copy(ROOT / "Makefile", self.root)
        (self.scripts / "go-modules.txt").write_text(".\n")
        names = ["superscalar-dep.sh", "versiongraph-archive.sh", "rules-archive.sh"]
        for name in names:
            self.tool(name, f'#!/bin/sh\necho "{name} $1" >>calls\necho -L{name}\n')
        self.tool("go", '#!/bin/sh\necho "$CGO_LDFLAGS"\n')
        calls = self.root / "calls"
        self.command("make", "clean")
        self.assertFalse(calls.exists())
        output = self.command("make", "go-vet", "map-walk-check")
        self.assertEqual(output.count(" ".join(f"-L{name}" for name in names)), 2)
        self.assertEqual(calls.read_text().splitlines(), [f"{name} --print" for name in names])
        self.assertIn("-Lcustom", self.command("make", "go-vet", "CGO_LDFLAGS=-Lcustom"))

    def test_make_and_ci_run_the_same_rust_groups(self) -> None:
        script = (ROOT / "scripts/rust-checks.sh").read_text()
        groups = sorted(re.findall(r"^  ([\w-]+)\)$", script, re.M))
        self.assertIn("rules-lint", groups)
        for source in ("Makefile", ".github/workflows/ci.yml"):
            with self.subTest(source=source):
                calls = re.findall(r"scripts/rust-checks\.sh ([\w-]+)", (ROOT / source).read_text())
                self.assertEqual(sorted(calls), groups)

    def test_smoke_cleans_up_on_failure(self) -> None:
        self.command(ROOT / "scripts/cli-smoke.sh", "false", success=False)
        self.assertEqual(list(self.root.glob("superschematic-cli-smoke.*")), [])

    def archive_tools(self) -> None:
        (self.scripts / "lib").mkdir()
        shutil.copy(ROOT / "scripts/lib/archive.sh", self.scripts / "lib")
        core = self.root / "third_party/superscalar/crates/core"
        core.mkdir(parents=True)
        (core / "Cargo.toml").touch()
        self.tool("go", '#!/bin/sh\ncase "$2" in GOOS) echo linux;; GOARCH) echo amd64;; esac\n')
        self.tool("cargo", """#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
assert os.environ['RUSTUP_TOOLCHAIN'] == '1.2.3'
manifest = sys.argv[sys.argv.index('--manifest-path') + 1]
archive = Path.cwd() / 'output archive.a'
archive.write_text(' '.join(sys.argv))
print(json.dumps(dict(reason='compiler-artifact', manifest_path=manifest,
                      target=dict(kind=['staticlib'], name='test'), filenames=[str(archive)])))
""")

    def test_archives(self) -> None:
        self.archive_tools()
        for binding, library in [
            ("versiongraph", "versiongraph"), ("dataplane", "dataplane_jit"),
            ("rules-handler", "rules_handler"), ("rules", "rules"),
        ]:
            with self.subTest(binding=binding):
                script = self.scripts / f"{binding}-archive.sh"
                shutil.copy(ROOT / "scripts" / script.name, script)
                go = self.root / "runtime" / binding / "go"
                dest = go / "lib/linux_amd64"
                self.assertEqual(self.command(script, "--print"), f"-L{dest}\n")
                self.assertFalse(dest.exists())
                self.assertEqual(self.command(script), f"-L{dest}\n")
                data = (dest / f"libsuperschematic_{library}.a").read_bytes()
                self.assertIn(b"--locked", data)
                stamp = (go / "archive_stamp_linux_amd64.go").read_text()
                tags = "dataplane_cgo && " if binding == "dataplane" else ""
                self.assertIn(f"//go:build {tags}linux && amd64", stamp)
                self.assertIn(f"package {binding.replace('-', '')}\n", stamp)
                self.assertIn(hashlib.sha256(data).hexdigest(), stamp)

    def test_project_rules(self) -> None:
        self.archive_tools()
        script = self.scripts / "rules-archive.sh"
        shutil.copy(ROOT / "scripts" / script.name, script)
        self.command(script)
        go = self.root / "runtime/rules/go"
        stock = go / "lib/linux_amd64/libsuperschematic_rules.a"
        stamp = go / "archive_stamp_linux_amd64.go"
        before = stock.read_bytes(), stamp.read_bytes()
        out = self.root / "project output"
        self.command(script, "--crate", ".", success=False)
        self.assertEqual(self.command(script, "--crate", ".", "--out", out), f"-L{out}\n")
        self.assertNotIn("--locked", (out / stock.name).read_text())
        self.assertEqual(before, (stock.read_bytes(), stamp.read_bytes()))
