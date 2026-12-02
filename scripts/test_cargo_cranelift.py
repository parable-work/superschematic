#!/usr/bin/env python3
"""Tests for scripts/cargo-cranelift.sh guardrails and LLVM package pins.

  python3 -m unittest discover -s scripts -p 'test_*.py'

Python 3.9+, standard library only.
"""
import os
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "scripts" / "cargo-cranelift.sh"


def run_wrapper(*args, cwd=None, env_overrides=None):
    env = os.environ.copy()
    env.pop("RUST_CRANELIFT_TOOLCHAIN", None)
    env.pop("CARGO_PROFILE_TEST_DEBUG", None)
    env.pop("ALLOW_CATCH_UNWIND_CRANELIFT", None)
    env.pop("CARGO_CRANELIFT_LLVM_PACKAGES", None)
    if env_overrides:
        env.update(env_overrides)
    return subprocess.run(
        ["bash", str(SCRIPT), *args],
        cwd=str(cwd or ROOT),
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )


class CargoCraneliftGuardrailsTest(unittest.TestCase):
    def test_refuses_release_and_dist_profiles(self):
        for bad in (
            ["--dry-run", "build", "--release"],
            ["--dry-run", "test", "-r"],
            ["--dry-run", "build", "--profile", "release"],
            ["--dry-run", "build", "--profile=dist"],
        ):
            res = run_wrapper(*bad, cwd=ROOT / "runtime" / "dataplane" / "rust")
            self.assertNotEqual(res.returncode, 0, f"expected refusal for {bad}")
            self.assertIn("stable LLVM", res.stderr)

    def test_refuses_wasm32_targets(self):
        for bad in (
            ["--dry-run", "build", "--target", "wasm32-unknown-unknown"],
            ["--dry-run", "build", "--target=wasm32-wasip1"],
        ):
            res = run_wrapper(*bad, cwd=ROOT / "runtime" / "dataplane" / "rust")
            self.assertNotEqual(res.returncode, 0, f"expected refusal for {bad}")
            self.assertIn("WebAssembly", res.stderr)

    def test_refuses_lint_and_release_subcommands(self):
        for subcmd in ("clippy", "llvm-cov", "miri", "fmt", "publish", "package"):
            res = run_wrapper("--dry-run", subcmd, cwd=ROOT / "runtime" / "dataplane" / "rust")
            self.assertNotEqual(res.returncode, 0, f"expected refusal for {subcmd}")
            self.assertIn("stable LLVM", res.stderr)

    def test_refuses_catch_unwind_crates_by_default(self):
        for rel in (
            Path("runtime", "http", "rust"),
            Path("runtime", "versiongraph", "rust"),
            Path("runtime", "versiongraph", "rust-engine"),
        ):
            res = run_wrapper("--dry-run", "test", cwd=ROOT / rel)
            self.assertNotEqual(res.returncode, 0, f"expected refusal for {rel}")
            self.assertIn("catch_unwind", res.stderr)

        # Also caught via --manifest-path from repository root.
        res = run_wrapper("--dry-run", "test", "--manifest-path", "runtime/http/rust/Cargo.toml")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("catch_unwind", res.stderr)

    def test_pins_present_crypto_and_simd_packages_to_llvm(self):
        res = run_wrapper(
            "--dry-run",
            "test",
            "--manifest-path",
            "runtime/dataplane/rust/Cargo.toml",
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("CARGO_UNSTABLE_CODEGEN_BACKEND=true", res.stdout)
        self.assertIn("CARGO_PROFILE_DEV_CODEGEN_BACKEND=cranelift", res.stdout)
        self.assertIn("CARGO_PROFILE_TEST_CODEGEN_BACKEND=cranelift", res.stdout)
        self.assertIn("CARGO_PROFILE_TEST_DEBUG=0", res.stdout)
        # dataplane Cargo.lock carries sha2 and zmij, not rsa or argon2.
        self.assertIn('profile.dev.package.sha2.codegen-backend', res.stdout)
        self.assertIn('profile.test.package.zmij.codegen-backend', res.stdout)
        self.assertNotIn('profile.dev.package.rsa.codegen-backend', res.stdout)
        self.assertNotIn('profile.dev.package.argon2.codegen-backend', res.stdout)

    def test_reads_pinned_nightly_from_tools_env_and_allows_override(self):
        res = run_wrapper("--dry-run", "test", cwd=ROOT / "runtime" / "schema" / "rust")
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("RUSTUP_TOOLCHAIN=nightly-", res.stdout)

        override = run_wrapper(
            "--dry-run",
            "test",
            cwd=ROOT / "runtime" / "schema" / "rust",
            env_overrides={"RUST_CRANELIFT_TOOLCHAIN": "nightly"},
        )
        self.assertEqual(override.returncode, 0, override.stderr)
        self.assertIn("RUSTUP_TOOLCHAIN=nightly\n", override.stdout)

    def test_auto_mode_routes_dev_builds_to_cranelift_and_others_to_llvm(self):
        # Dev test/build goes to Cranelift with dedicated target dir.
        for subcmd in ("test", "build", "run"):
            res = run_wrapper(
                "--dry-run",
                "--auto",
                subcmd,
                "--quiet",
                cwd=ROOT / "runtime" / "schema" / "rust",
                env_overrides={
                    "CARGO_CRANELIFT_REAL_CARGO": "/usr/local/bin/real-cargo",
                    "CARGO_CRANELIFT_TARGET_DIR": "/tmp/clif-target",
                },
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("MODE=cranelift", res.stdout)
            self.assertIn("CARGO_TARGET_DIR=/tmp/clif-target", res.stdout)
            self.assertIn("CMD: /usr/local/bin/real-cargo", res.stdout)

        # clippy, fmt, metadata, update, check, --release, wasm32, and catch_unwind
        # crates transparently fall back to stable LLVM.
        for args, cwd in (
            (["clippy", "--all-targets", "--", "-D", "warnings"], ROOT / "runtime" / "schema" / "rust"),
            (["fmt", "--check"], ROOT / "runtime" / "schema" / "rust"),
            (["metadata", "--locked"], ROOT / "runtime" / "schema" / "rust"),
            (["update", "--workspace"], ROOT / "runtime" / "schema" / "rust"),
            (["check", "--locked"], ROOT / "runtime" / "schema" / "rust"),
            (["build", "--release"], ROOT / "runtime" / "schema" / "rust"),
            (["build", "--target", "wasm32-unknown-unknown"], ROOT / "runtime" / "schema" / "rust"),
            (["test"], ROOT / "runtime" / "http" / "rust"),
        ):
            res = run_wrapper(
                "--dry-run",
                "--auto",
                *args,
                cwd=cwd,
                env_overrides={"CARGO_CRANELIFT_REAL_CARGO": "/usr/local/bin/real-cargo"},
            )
            self.assertEqual(res.returncode, 0, f"auto fallback failed for {args}: {res.stderr}")
            self.assertIn("MODE=llvm-fallback", res.stdout)
            self.assertIn("CMD: /usr/local/bin/real-cargo", res.stdout)


if __name__ == "__main__":
    unittest.main()
