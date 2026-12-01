// Build the core's WebAssembly binding (runtime/engine/rust/rules-wasm, the
// crate superschematic-rules-wasm of the engine's workspace, D103) for
// wasm32-unknown-unknown and copy the module into dist/, next to the
// compiled index.js that loads it by default, as
// runtime/versiongraph/typescript's script builds the version graph's.
// Needs cargo and the toolchain tools.env's RUST_VERSION names, with the
// wasm32-unknown-unknown target
// (rustup toolchain install <RUST_VERSION> --target wasm32-unknown-unknown).
// cargo builds with that toolchain whatever rustup's default is, unless
// RUSTUP_TOOLCHAIN already names one. It builds with the workspace's dist
// profile, what a release ships: one codegen unit and LTO across the
// crates, and no symbol table, which keeps the module about a third
// smaller than a release build's.
//
// A module the same as the one dist/ holds is left as it is, so a build
// that changes nothing moves no file a reader or a build stamp watches
// (internal/testpaths' BuildRulesPackage); a new one is moved in whole, by
// a rename, so a reader never sees half of it.
//
// Without cargo on PATH, the module comes prebuilt (D82):
// scripts/prebuilt_deps.py downloads the one the prebuilt-deps workflow
// built from these sources, checks it against the manifest prebuilt.pin
// pins, and stages it in prebuilt/, which this script copies.
import { execFileSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, readFileSync, renameSync } from "node:fs";
import { delimiter, dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const checkout = join(root, "..", "..", "..");
const workspace = join(checkout, "runtime", "engine", "rust");
const name = "superschematic_rules_wasm.wasm";

const toolsEnv = join(checkout, "tools.env");
const rustVersion = readFileSync(toolsEnv, "utf8").match(/^RUST_VERSION=(\S+)/m)?.[1];
if (!rustVersion) {
  throw new Error(`${toolsEnv} has no RUST_VERSION= line`);
}

const onPath = (tool) =>
  (process.env.PATH ?? "").split(delimiter).some((dir) => dir !== "" && existsSync(join(dir, tool)));

let built;
if (onPath("cargo")) {
  execFileSync("cargo", ["build", "--profile", "dist", "--target", "wasm32-unknown-unknown", "-p", "superschematic-rules-wasm"], {
    cwd: workspace,
    env: { ...process.env, RUSTUP_TOOLCHAIN: process.env.RUSTUP_TOOLCHAIN || rustVersion },
    stdio: "inherit",
  });
  const target = process.env.CARGO_TARGET_DIR || join(workspace, "target");
  built = join(target, "wasm32-unknown-unknown", "dist", name);
} else {
  console.error("build-wasm: cargo is not on PATH, so the behaviors' core's module comes prebuilt (D82)");
  execFileSync("python3", [join(checkout, "scripts", "prebuilt_deps.py"), "fetch", "rules", "--only", "rules-wasm"], {
    stdio: "inherit",
  });
  built = join(root, "prebuilt", name);
}
const out = join(root, "dist", name);
mkdirSync(join(root, "dist"), { recursive: true });
if (!existsSync(out) || !readFileSync(out).equals(readFileSync(built))) {
  const staged = `${out}.${process.pid}.tmp`;
  copyFileSync(built, staged);
  renameSync(staged, out);
}
