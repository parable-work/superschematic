"""Tests for prebuilt_deps.py: the prebuilt dependencies a checkout without
Rust stages (D82).

Each test copies the script into a checkout of its own, with the pins it
keys on and stand-ins for every build product, packs them as the
prebuilt-deps workflow does, writes the manifests, removes what a build
left, and fetches through a file:// URL, as a published release is fetched
over https://. Run with `python3 -m unittest discover -s scripts -p 'test_*.py'`.
"""

import hashlib
import io
import json
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent / "prebuilt_deps.py"
RULES_SOURCES = SCRIPT.parent.parent / "prebuilt-rules.sources"
RULES_ARCHIVE = Path(__file__).resolve().parent / "rules-archive.sh"
ARCHIVE_LIB = Path(__file__).resolve().parent / "lib" / "archive.sh"
RULES_BUILD_WASM = Path(__file__).resolve().parent.parent / "runtime/rules/typescript/scripts/build-wasm.mjs"
PLATFORM = "linux-x64"

# The stand-ins for a build's products, by path in the checkout.
BUILT = {
    "third_party/superscalar/LICENSE": "Apache-2.0\n",
    "third_party/superscalar/go/go.mod": "module github.com/parable-work/superscalar/go\n",
    "third_party/superscalar/go/go.sum": "",
    "third_party/superscalar/go/binding.go": "package superscalar\n",
    "third_party/superscalar/go/binding_test.go": "package superscalar\n",
    "third_party/superscalar/go/include/superscalar.h": "/* the C ABI */\n",
    "third_party/superscalar/go/lib/linux_amd64/libsuperscalar_ffi.a": "superscalar archive\n",
    "third_party/superscalar/bindings/typescript/package.json": '{"name": "superscalar"}\n',
    "third_party/superscalar/bindings/typescript/src/index.ts": "export {};\n",
    "third_party/superscalar/bindings/typescript/dist/esm/validation.js": "export {};\n",
    "third_party/superscalar/bindings/typescript/dist/browser/backend.js": "export {};\n",
    "third_party/superscalar/bindings/typescript/dist/browser/wasm-inline.js": 'export default "AGFzbQ==";\n',
    "third_party/superscalar/bindings/typescript/dist/workerd/backend.js": "export {};\n",
    "third_party/superscalar/bindings/typescript/native/index.js": "module.exports = {};\n",
    "third_party/superscalar/bindings/typescript/native/index.d.ts": "export {};\n",
    "third_party/superscalar/bindings/typescript/native/superscalar-napi.linux-x64-gnu.node": "addon\n",
    "runtime/versiongraph/go/lib/linux_amd64/libsuperschematic_versiongraph.a": "version graph archive\n",
    "runtime/versiongraph/rust/target/wasm32-unknown-unknown/release/superschematic_versiongraph.wasm": "\0asm wasm\n",
    "runtime/rules/go/lib/linux_amd64/libsuperschematic_rules.a": "rules archive\n",
    "runtime/engine/rust/target/wasm32-unknown-unknown/dist/superschematic_rules_wasm.wasm": "\0asm rules wasm\n",
}

# The sources a key reads.
SOURCES = {
    "tools.env": "RUST_VERSION=1.99.0\nWASM_PACK_VERSION=0.15.0\n",
    "superscalar.pin": "commit=62b300e78ba95b6d25365918575d2351be9d99f9\n",
    "runtime/versiongraph/rust/Cargo.toml": "[package]\nname = \"superschematic-versiongraph\"\n",
    "runtime/versiongraph/rust/Cargo.lock": "version = 4\n",
    "runtime/versiongraph/rust/order-keys/Cargo.toml": '[package]\nname = "superschematic-order-keys"\n',
    "runtime/versiongraph/rust/order-keys/src/lib.rs": "pub fn keys() {}\n",
    "runtime/versiongraph/rust/src/lib.rs": "pub fn compose() {}\n",
    "runtime/engine/rust/Cargo.toml": "[workspace]\nmembers = [\"ifc\", \"rules\", \"rules-behaviors\", \"rules-wasm\"]\n",
    "runtime/schema/rust/src/richtext_core/vocab.rs": "pub const VERSION: i64 = 1;\n",
    "runtime/engine/rust/Cargo.lock": "version = 4\n",
    "runtime/engine/rust/ifc/Cargo.toml": "[package]\nname = \"superschematic-ifc\"\n",
    "runtime/engine/rust/ifc/src/lib.rs": "pub fn check() {}\n",
    "runtime/engine/rust/patches/loro-internal/src/lib.rs": "pub fn patch() {}\n",
    "runtime/engine/rust/rules/Cargo.toml": "[package]\nname = \"superschematic-rules\"\n",
    "runtime/engine/rust/rules/src/lib.rs": "pub fn run() {}\n",
    "runtime/engine/rust/rules-behaviors/Cargo.toml": "[package]\nname = \"superschematic-rules-behaviors\"\n",
    "runtime/engine/rust/rules-behaviors/declarations/Workflow.behavior.json": "{\"name\":\"Workflow\"}\n",
    "runtime/engine/rust/rules-behaviors/src/lib.rs": "pub fn core() {}\n",
    "runtime/engine/rust/rules-wasm/Cargo.toml": "[package]\nname = \"superschematic-rules-wasm\"\n",
    "runtime/engine/rust/rules-wasm/src/lib.rs": "pub extern \"C\" fn rules_alloc() {}\n",
}


def sha256(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


class PrebuiltDepsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="prebuilt-test-"))
        self.addCleanup(shutil.rmtree, self.tmp)
        self.repo = self.tmp / "checkout"
        (self.repo / "scripts").mkdir(parents=True)
        shutil.copy(SCRIPT, self.repo / "scripts" / "prebuilt_deps.py")
        shutil.copy(RULES_SOURCES, self.repo)
        for files in (SOURCES, BUILT):
            for name, content in files.items():
                path = self.repo / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content)
        self.releases = self.tmp / "releases"
        self.env = dict(os.environ)
        for name in list(self.env):
            if name.startswith("SUPERSCHEMATIC_PREBUILT_"):
                del self.env[name]
        self.env.update({
            "SUPERSCHEMATIC_PREBUILT_PLATFORM": PLATFORM,
            "SUPERSCHEMATIC_PREBUILT_URL": self.releases.as_uri(),
        })

    def run_script(self, *args, check=True):
        result = subprocess.run(
            [sys.executable, str(self.repo / "scripts" / "prebuilt_deps.py"), *args],
            cwd=self.repo, env=self.env, capture_output=True, text=True,
        )
        if check and result.returncode != 0:
            self.fail(f"prebuilt_deps.py {' '.join(args)}: {result.returncode}\n{result.stdout}{result.stderr}")
        return result

    def publish(self):
        """Packs every built product for PLATFORM, writes each manifest, and
        removes what the build left, as a checkout without Rust has it."""
        self.run_script("pack", PLATFORM, str(self.releases), "--wasm")
        digests = {}
        for family in ("superscalar", "versiongraph", "rules"):
            manifest = Path(self.run_script("manifest", str(self.releases), family, "--platforms", PLATFORM).stdout.strip())
            digests[family] = sha256(manifest)
        for name in BUILT:
            (self.repo / name).unlink()
        return digests

    def trust(self, digests):
        for family, digest in digests.items():
            self.env[f"SUPERSCHEMATIC_PREBUILT_{family.upper()}_MANIFEST_SHA256"] = digest

    def tag(self, family):
        return self.run_script("tag", family).stdout.strip()

    def test_fetch_stages_every_build_product(self):
        self.trust(self.publish())
        self.run_script("fetch", "superscalar")
        self.run_script("fetch", "versiongraph")
        self.run_script("fetch", "rules")
        for name, content in BUILT.items():
            if name.endswith("_test.go"):
                self.assertFalse((self.repo / name).exists(), f"{name} is staged, but no test ships")
                continue
            if name.startswith("runtime/versiongraph/rust/target/"):
                name = "runtime/versiongraph/typescript/prebuilt/superschematic_versiongraph.wasm"
            elif name.startswith("runtime/engine/rust/target/"):
                name = "runtime/rules/typescript/prebuilt/superschematic_rules_wasm.wasm"
            self.assertEqual((self.repo / name).read_text(), content, name)
        stamp = (self.repo / "runtime/versiongraph/go/archive_stamp_linux_amd64.go").read_text()
        archive = self.repo / "runtime/versiongraph/go/lib/linux_amd64/libsuperschematic_versiongraph.a"
        self.assertIn(f'const archiveSHA256 = "{sha256(archive)}"', stamp)
        rules_stamp = (self.repo / "runtime/rules/go/archive_stamp_linux_amd64.go").read_text()
        rules_archive = self.repo / "runtime/rules/go/lib/linux_amd64/libsuperschematic_rules.a"
        self.assertIn("package rules", rules_stamp)
        self.assertIn(f'const archiveSHA256 = "{sha256(rules_archive)}"', rules_stamp)
        # A second fetch finds each staged and downloads no tarball.
        again = self.run_script("fetch", "superscalar")
        self.assertIn("staged already", again.stderr)
        again_rules_go = self.run_script("fetch", "rules", "--only", "rules-go")
        self.assertIn("staged already", again_rules_go.stderr)
        again_rules = self.run_script("fetch", "rules", "--only", "rules-wasm")
        self.assertIn("staged already", again_rules.stderr)

    def test_fetch_alone_stages_the_go_binding(self):
        self.trust(self.publish())
        self.run_script("fetch", "superscalar", "--only", "superscalar-go")
        self.assertTrue((self.repo / "third_party/superscalar/go/lib/linux_amd64/libsuperscalar_ffi.a").is_file())
        self.assertFalse((self.repo / "third_party/superscalar/bindings/typescript/dist/browser/backend.js").exists())

    def test_a_tarball_whose_digest_differs_is_refused(self):
        self.trust(self.publish())
        tarball = self.releases / self.tag("superscalar") / f"superscalar-go_{PLATFORM}.tar.gz"
        data = bytearray(tarball.read_bytes())
        data[len(data) // 2] ^= 0xFF
        tarball.write_bytes(bytes(data))
        result = self.run_script("fetch", "superscalar", check=False)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("not the manifest's", result.stderr)
        self.assertIn("refusing it", result.stderr)
        self.assertFalse((self.repo / "third_party/superscalar/go/lib/linux_amd64/libsuperscalar_ffi.a").exists())

    def test_a_manifest_whose_digest_differs_is_refused(self):
        digests = self.publish()
        manifest = self.releases / self.tag("versiongraph") / "manifest.json"
        manifest.write_text(manifest.read_text().replace('"artifacts"', '"artifacts" ', 1))
        self.trust(digests)
        result = self.run_script("fetch", "versiongraph", check=False)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("not the pinned", result.stderr)

    def test_rules_key_tracks_ifc_and_patched_crate(self):
        before = self.run_script("key", "rules").stdout
        for member in ("ifc/Cargo.toml", "ifc/src/lib.rs", "patches/loro-internal/src/lib.rs"):
            with self.subTest(member=member):
                path = self.repo / "runtime/engine/rust" / member
                original = path.read_bytes()
                path.write_bytes(original + b"\n")
                self.assertNotEqual(before, self.run_script("key", "rules").stdout)
                path.write_bytes(original)

    def test_rules_key_tracks_schema_runtime(self):
        before = self.run_script("key", "rules").stdout
        vocab = self.repo / "runtime/schema/rust/src/richtext_core/vocab.rs"
        vocab.write_text(vocab.read_text() + "\n")
        self.assertNotEqual(before, self.run_script("key", "rules").stdout)

    def test_shared_order_keys_rebuild_both_artifacts(self):
        for family in ("rules", "versiongraph"):
            for name in ("Cargo.toml", "src/lib.rs"):
                with self.subTest(family=family, name=name):
                    before = self.run_script("key", family).stdout
                    path = self.repo / "runtime/versiongraph/rust/order-keys" / name
                    original = path.read_bytes()
                    path.write_bytes(original + b"\n")
                    self.assertNotEqual(before, self.run_script("key", family).stdout)
                    path.write_bytes(original)

    def test_rules_key_requires_a_valid_source_list(self):
        path = self.repo / RULES_SOURCES.name
        path.unlink()
        for text in (None, "# empty\n", "@checkout\n", "@checkout\n../outside\n", "../outside\n", "/absolute\n", "rules/*\n"):
            with self.subTest(text=text):
                if text is not None:
                    path.write_text(text)
                result = self.run_script("key", "rules", check=False)
                self.assertEqual(result.returncode, 1)
                self.assertIn(path.name, result.stderr)
        self.run_script("key", "versiongraph")

    def test_the_pin_must_name_this_checkouts_key(self):
        self.publish()
        result = self.run_script("fetch", "superscalar", check=False)
        self.assertIn("prebuilt.pin pins no prebuilt superscalar yet", result.stderr)
        self.run_script("pin", "superscalar", "versiongraph", "rules")
        pin = (self.repo / "prebuilt.pin").read_text()
        self.assertIn("pin superscalar versiongraph rules", pin)
        self.assertIn("superscalar_key=" + self.run_script("key", "superscalar").stdout.strip(), pin)
        self.assertIn("rules_key=" + self.run_script("key", "rules").stdout.strip(), pin)
        self.run_script("fetch", "superscalar")
        self.run_script("fetch", "rules")
        # Another superscalar commit is another key, which the pin does not
        # name.
        (self.repo / "superscalar.pin").write_text("commit=0000000000000000000000000000000000000000\n")
        result = self.run_script("fetch", "superscalar", check=False)
        self.assertEqual(result.returncode, 1)
        self.assertIn("but this checkout's inputs give", result.stderr)
        # An edit of the version graph's sources is another key too.
        (self.repo / "runtime/versiongraph/rust/src/lib.rs").write_text("pub fn compose() { todo!() }\n")
        result = self.run_script("fetch", "versiongraph", check=False)
        self.assertIn("but this checkout's inputs give", result.stderr)
        # An edit of a rules source file or a behavior declaration changes the
        # rules key as well, while an unrelated file under the engine workspace
        # does not.
        rules_key_before = self.run_script("key", "rules").stdout.strip()
        unrelated = self.repo / "runtime/engine/rust/rules/README.md"
        unrelated.write_text("# docs\n")
        self.assertEqual(self.run_script("key", "rules").stdout.strip(), rules_key_before)
        rules_src = self.repo / "runtime/engine/rust/rules/src/lib.rs"
        orig_rules_src = rules_src.read_text()
        rules_src.write_text("pub fn run() { todo!() }\n")
        result = self.run_script("fetch", "rules", check=False)
        self.assertEqual(result.returncode, 1)
        self.assertIn("but this checkout's inputs give", result.stderr)
        rules_src.write_text(orig_rules_src)
        self.assertEqual(self.run_script("key", "rules").stdout.strip(), rules_key_before)
        decl = self.repo / "runtime/engine/rust/rules-behaviors/declarations/Workflow.behavior.json"
        decl.write_text('{"name":"Workflow","changed":true}\n')
        result = self.run_script("fetch", "rules", check=False)
        self.assertEqual(result.returncode, 1)
        self.assertIn("but this checkout's inputs give", result.stderr)

    def test_pin_through_gh_writes_each_manifest_where_it_reads_it(self):
        # CI sets GH_TOKEN alone, so download goes through gh, which writes
        # the asset under its own name with --dir; pin reads
        # <family>-manifest.json (#657). A stand-in gh serves the releases
        # from disk as `gh release download` does.
        digests = self.publish()
        bin_dir = self.tmp / "bin"
        bin_dir.mkdir()
        gh = bin_dir / "gh"
        gh.write_text(
            f"#!{sys.executable}\n"
            "import os, shutil, sys\n"
            "from pathlib import Path\n"
            "args = sys.argv[1:]\n"
            "assert args[:2] == ['release', 'download'], args\n"
            "tag = args[2]\n"
            "rest = [a for a in args[3:] if a != '--clobber']\n"
            "opts = dict(zip(rest[0::2], rest[1::2]))\n"
            "pattern = opts['--pattern']\n"
            "source = Path(os.environ['FAKE_GH_RELEASES']) / tag / pattern\n"
            "if not source.is_file():\n"
            "    sys.exit(f'release asset not found: {tag}/{pattern}')\n"
            "dest = Path(opts['--output']) if '--output' in opts else Path(opts.get('--dir', '.')) / pattern\n"
            "shutil.copy(source, dest)\n"
        )
        gh.chmod(0o755)
        del self.env["SUPERSCHEMATIC_PREBUILT_URL"]
        self.env.pop("GITHUB_TOKEN", None)
        self.env["GH_TOKEN"] = "unused"
        self.env["FAKE_GH_RELEASES"] = str(self.releases)
        self.env["PATH"] = str(bin_dir) + os.pathsep + self.env.get("PATH", "")
        self.run_script("pin", "superscalar", "versiongraph", "rules")
        pin = (self.repo / "prebuilt.pin").read_text()
        for family, digest in digests.items():
            self.assertIn(f"{family}_manifest_sha256={digest}", pin)
        self.run_script("fetch", "superscalar")
        self.assertTrue((self.repo / "third_party/superscalar/go/include/superscalar.h").is_file())

    def test_a_tarball_that_leaves_its_directory_is_refused(self):
        digests = self.publish()
        tag = self.tag("superscalar")
        tarball = self.releases / tag / f"superscalar-go_{PLATFORM}.tar.gz"
        with tarfile.open(tarball, "w:gz") as tar:
            info = tarfile.TarInfo("../../escaped.txt")
            info.size = 3
            tar.addfile(info, io.BytesIO(b"bad"))
        # Its manifest lists the new tarball, so only the path refuses it.
        manifest = self.releases / tag / "manifest.json"
        data = json.loads(manifest.read_text())
        for entry in data["artifacts"]:
            if entry["file"] == tarball.name:
                entry["sha256"], entry["size"] = sha256(tarball), tarball.stat().st_size
        manifest.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n")
        digests["superscalar"] = sha256(manifest)
        self.trust(digests)
        result = self.run_script("fetch", "superscalar", check=False)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("which is no plain file inside it", result.stderr)
        self.assertFalse((self.tmp / "escaped.txt").exists())

    def test_manifest_needs_every_platform(self):
        self.run_script("pack", PLATFORM, str(self.releases))
        result = self.run_script("manifest", str(self.releases), "superscalar", check=False)
        self.assertEqual(result.returncode, 1)
        self.assertIn("superscalar-go_linux-arm64.tar.gz is missing", result.stderr)

    def test_rules_pack_without_wasm_packs_rules_go_and_manifest_checks_both(self):
        self.run_script("pack", PLATFORM, str(self.releases))
        rules_dir = self.releases / self.tag("rules")
        self.assertTrue((rules_dir / f"rules-go_{PLATFORM}.tar.gz").is_file())
        self.assertFalse((rules_dir / "rules-wasm.tar.gz").exists())
        result = self.run_script("manifest", str(self.releases), "rules", "--platforms", PLATFORM, check=False)
        self.assertEqual(result.returncode, 1)
        self.assertIn("rules-wasm.tar.gz is missing", result.stderr)
        # Packing with --wasm adds the platform-independent wasm tarball, so
        # manifest lists both rules-go_<platform> and rules-wasm.
        self.run_script("pack", PLATFORM, str(self.releases), "--wasm")
        self.assertTrue((rules_dir / "rules-wasm.tar.gz").is_file())
        manifest = Path(self.run_script("manifest", str(self.releases), "rules", "--platforms", PLATFORM).stdout.strip())
        data = json.loads(manifest.read_text())
        self.assertEqual(data["family"], "rules")
        self.assertEqual(
            [a["file"] for a in data["artifacts"]],
            [f"rules-go_{PLATFORM}.tar.gz", "rules-wasm.tar.gz"],
        )

    def test_rules_archive_stages_prebuilt_with_flag_and_without_cargo(self):
        (self.repo / "scripts" / "lib").mkdir(parents=True, exist_ok=True)
        shutil.copy(RULES_ARCHIVE, self.repo / "scripts" / "rules-archive.sh")
        shutil.copy(ARCHIVE_LIB, self.repo / "scripts" / "lib" / "archive.sh")
        (self.repo / "scripts" / "rules-archive.sh").chmod(0o755)
        self.publish()
        self.run_script("pin", "rules")

        # Build a minimal PATH with bash, python3, and a go shim reporting
        # linux/amd64, and without cargo.
        bin_dir = self.tmp / "bin-rules-archive"
        bin_dir.mkdir()
        for tool in ("bash", "dirname", "pwd", "mkdir", "cp", "rm", "mktemp", "cmp", "cat", "grep", "cut"):
            found = shutil.which(tool)
            if found is not None:
                (bin_dir / tool).symlink_to(found)
        (bin_dir / "python3").symlink_to(sys.executable)
        git = shutil.which("git")
        if git is not None:
            (bin_dir / "git").symlink_to(git)
        go_shim = bin_dir / "go"
        go_shim.write_text(
            "#!/bin/sh\n"
            "if [ \"$1\" = \"env\" ] && [ \"$2\" = \"GOOS\" ]; then echo linux; exit 0; fi\n"
            "if [ \"$1\" = \"env\" ] && [ \"$2\" = \"GOARCH\" ]; then echo amd64; exit 0; fi\n"
            "if [ \"$1\" = \"env\" ] && [ \"$2\" = \"GOOS\" ] && [ \"$3\" = \"GOARCH\" ]; then echo linux; echo amd64; exit 0; fi\n"
            "exit 1\n"
        )
        go_shim.chmod(0o755)
        env = dict(self.env)
        env["PATH"] = str(bin_dir)
        self.assertIsNone(shutil.which("cargo", path=env["PATH"]))

        script = str(self.repo / "scripts" / "rules-archive.sh")
        want_dir = self.repo / "runtime/rules/go/lib/linux_amd64"
        want_archive = want_dir / "libsuperschematic_rules.a"
        want_stamp = self.repo / "runtime/rules/go/archive_stamp_linux_amd64.go"
        want_bytes = BUILT["runtime/rules/go/lib/linux_amd64/libsuperschematic_rules.a"]

        # Without cargo, a plain call falls back to prebuilt rules-go.
        fallback = subprocess.run([script], cwd=self.repo, env=env, capture_output=True, text=True)
        if fallback.returncode != 0:
            self.fail(f"rules-archive.sh fallback failed: {fallback.returncode}\n{fallback.stdout}{fallback.stderr}")
        self.assertIn("cargo is not on PATH", fallback.stderr)
        self.assertEqual(fallback.stdout.strip(), f"-L{want_dir}")
        self.assertEqual(want_archive.read_text(), want_bytes)
        self.assertIn(f'const archiveSHA256 = "{sha256(want_archive)}"', want_stamp.read_text())
        self.assertFalse((self.repo / "runtime/rules/typescript/prebuilt/superschematic_rules_wasm.wasm").exists())

        # Explicit --prebuilt works and reuses the already-staged archive.
        explicit = subprocess.run([script, "--prebuilt"], cwd=self.repo, env=env, capture_output=True, text=True)
        if explicit.returncode != 0:
            self.fail(f"rules-archive.sh --prebuilt failed: {explicit.returncode}\n{explicit.stdout}{explicit.stderr}")
        self.assertIn("staged already", explicit.stderr)
        self.assertEqual(explicit.stdout.strip(), f"-L{want_dir}")

        # --crate without cargo must fail rather than staging the stock archive.
        crate_dir = self.tmp / "project-crate"
        crate_dir.mkdir()
        out_dir = self.tmp / "project-out"
        project = subprocess.run(
            [script, "--crate", str(crate_dir), "--out", str(out_dir)],
            cwd=self.repo, env=env, capture_output=True, text=True,
        )
        self.assertEqual(project.returncode, 1)
        self.assertIn("--crate", project.stderr)

    def test_rules_build_wasm_stages_prebuilt_without_cargo(self):
        node = shutil.which("node")
        if node is None:
            self.skipTest("node is not on PATH")
        build_wasm = self.repo / "runtime/rules/typescript/scripts/build-wasm.mjs"
        build_wasm.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy(RULES_BUILD_WASM, build_wasm)
        self.publish()
        self.run_script("pin", "rules")
        # Build a PATH with node, python3, and git (if present), and no cargo.
        bin_dir = self.tmp / "bin-no-cargo"
        bin_dir.mkdir()
        (bin_dir / "node").symlink_to(node)
        (bin_dir / "python3").symlink_to(sys.executable)
        git = shutil.which("git")
        if git is not None:
            (bin_dir / "git").symlink_to(git)
        env = dict(self.env)
        env["PATH"] = str(bin_dir)
        self.assertIsNone(shutil.which("cargo", path=env["PATH"]))

        first = subprocess.run(
            [str(bin_dir / "node"), str(build_wasm)],
            cwd=self.repo / "runtime/rules/typescript",
            env=env,
            capture_output=True,
            text=True,
        )
        if first.returncode != 0:
            self.fail(f"build-wasm.mjs failed: {first.returncode}\n{first.stdout}{first.stderr}")
        self.assertIn("cargo is not on PATH", first.stderr)
        want = BUILT["runtime/engine/rust/target/wasm32-unknown-unknown/dist/superschematic_rules_wasm.wasm"]
        prebuilt_file = self.repo / "runtime/rules/typescript/prebuilt/superschematic_rules_wasm.wasm"
        dist_file = self.repo / "runtime/rules/typescript/dist/superschematic_rules_wasm.wasm"
        self.assertEqual(prebuilt_file.read_text(), want)
        self.assertEqual(dist_file.read_text(), want)
        self.assertEqual([p.name for p in dist_file.parent.iterdir()], ["superschematic_rules_wasm.wasm"])

        # A second run with identical bytes leaves dist/ untouched (same inode and mtime).
        os.utime(dist_file, (1_700_000_000, 1_700_000_000))
        before = dist_file.stat()
        second = subprocess.run(
            [str(bin_dir / "node"), str(build_wasm)],
            cwd=self.repo / "runtime/rules/typescript",
            env=env,
            capture_output=True,
            text=True,
        )
        if second.returncode != 0:
            self.fail(f"build-wasm.mjs second run failed: {second.returncode}\n{second.stdout}{second.stderr}")
        after = dist_file.stat()
        self.assertEqual(after.st_ino, before.st_ino)
        self.assertEqual(after.st_mtime_ns, before.st_mtime_ns)

        # If dist/ holds stale bytes, build-wasm.mjs replaces it atomically
        # without leaving any temporary file behind.
        dist_file.write_text("stale wasm\n")
        third = subprocess.run(
            [str(bin_dir / "node"), str(build_wasm)],
            cwd=self.repo / "runtime/rules/typescript",
            env=env,
            capture_output=True,
            text=True,
        )
        if third.returncode != 0:
            self.fail(f"build-wasm.mjs third run failed: {third.returncode}\n{third.stdout}{third.stderr}")
        self.assertEqual(dist_file.read_text(), want)
        self.assertEqual([p.name for p in dist_file.parent.iterdir()], ["superschematic_rules_wasm.wasm"])


if __name__ == "__main__":
    unittest.main()
