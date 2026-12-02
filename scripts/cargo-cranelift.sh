#!/usr/bin/env bash
# Opt-in rustc_codegen_cranelift (cg_clif) wrapper for fast Rust dev/test
# builds.
#
# Usage:
#   scripts/cargo-cranelift.sh [--dry-run] <cargo-args...>
#   scripts/cargo-cranelift.sh --install
#
# Guardrails enforced automatically:
#   - Refuses --release / --profile release / --profile dist (production builds
#     always stay on stable LLVM).
#   - Refuses wasm32 targets (Cranelift compiles to native CPUs, not Wasm).
#   - Refuses clippy, llvm-cov, miri, fmt, doc, publish, and package.
#   - Refuses crates with catch_unwind panic-recovery suites (runtime/http/rust,
#     runtime/versiongraph/rust*) unless ALLOW_CATCH_UNWIND_CRANELIFT=1 is set.
#   - Pins crypto and SIMD crates present in Cargo.lock (sha2, ring, argon2,
#     rand, rsa, aes-gcm, zmij, vsimd, safe_arch, num-bigint-dig) back to LLVM
#     via per-package profile overrides to avoid SSE2/crypto regressions.
#   - Sets CARGO_PROFILE_TEST_DEBUG=0 (unless overridden) to contain target
#     directory growth.
#
# Override the toolchain with RUST_CRANELIFT_TOOLCHAIN (for example `nightly`)
# when you already have a compatible nightly with rustc-codegen-cranelift-preview
# installed.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

# Load RUST_CRANELIFT_NIGHTLY from tools.env when RUST_CRANELIFT_TOOLCHAIN is unset.
DEFAULT_NIGHTLY=""
if [ -f "$REPO_ROOT/tools.env" ]; then
  DEFAULT_NIGHTLY="$(sed -n 's/^RUST_CRANELIFT_NIGHTLY=//p' "$REPO_ROOT/tools.env" | head -n 1)"
fi
TOOLCHAIN="${RUST_CRANELIFT_TOOLCHAIN:-${DEFAULT_NIGHTLY:-nightly}}"

# Crates that should stay on LLVM even when the workspace uses Cranelift.
LLVM_PIN_CANDIDATES=(
  sha2
  ring
  argon2
  rand
  rsa
  aes-gcm
  zmij
  vsimd
  safe_arch
  num-bigint-dig
)

DRY_RUN=0
if [ $# -eq 0 ]; then
  echo "usage: scripts/cargo-cranelift.sh [--dry-run] <cargo-args...>" >&2
  echo "       scripts/cargo-cranelift.sh --install" >&2
  exit 2
fi

if [ "$1" = "--install" ]; then
  echo "Installing $TOOLCHAIN with rustc-codegen-cranelift-preview..."
  exec rustup toolchain install "$TOOLCHAIN" --profile minimal --component rustc-codegen-cranelift-preview
fi

if [ "$1" = "--dry-run" ]; then
  DRY_RUN=1
  shift
fi

if [ $# -eq 0 ]; then
  echo "cargo-cranelift: missing cargo subcommand (e.g. test, build, run)" >&2
  exit 2
fi

# Inspect arguments for forbidden flags, forbidden subcommands, and --manifest-path.
SUBCMD=""
MANIFEST_PATH=""
EXPECT_PROFILE=0
EXPECT_TARGET=0
EXPECT_MANIFEST=0

for arg in "$@"; do
  if [ "$EXPECT_PROFILE" -eq 1 ]; then
    EXPECT_PROFILE=0
    case "$arg" in
      release|dist|bench)
        echo "cargo-cranelift: refusing --profile $arg; use stable LLVM for optimized/release builds" >&2
        exit 2
        ;;
    esac
    continue
  fi
  if [ "$EXPECT_TARGET" -eq 1 ]; then
    EXPECT_TARGET=0
    case "$arg" in
      wasm32*)
        echo "cargo-cranelift: refusing --target $arg; Cranelift does not target WebAssembly" >&2
        exit 2
        ;;
    esac
    continue
  fi
  if [ "$EXPECT_MANIFEST" -eq 1 ]; then
    EXPECT_MANIFEST=0
    MANIFEST_PATH="$arg"
    continue
  fi

  case "$arg" in
    --release|-r)
      echo "cargo-cranelift: refusing $arg; use stable LLVM for release builds" >&2
      exit 2
      ;;
    --profile)
      EXPECT_PROFILE=1
      ;;
    --profile=release|--profile=dist|--profile=bench)
      echo "cargo-cranelift: refusing $arg; use stable LLVM for optimized/release builds" >&2
      exit 2
      ;;
    --target)
      EXPECT_TARGET=1
      ;;
    --target=wasm32*)
      echo "cargo-cranelift: refusing $arg; Cranelift does not target WebAssembly" >&2
      exit 2
      ;;
    --manifest-path)
      EXPECT_MANIFEST=1
      ;;
    --manifest-path=*)
      MANIFEST_PATH="${arg#--manifest-path=}"
      ;;
    +*)
      echo "cargo-cranelift: do not pass a +toolchain override; set RUST_CRANELIFT_TOOLCHAIN instead" >&2
      exit 2
      ;;
    -*)
      ;;
    *)
      if [ -z "$SUBCMD" ]; then
        SUBCMD="$arg"
      fi
      ;;
  esac
done

case "$SUBCMD" in
  clippy|llvm-cov|miri|fmt|doc|publish|package)
    echo "cargo-cranelift: refusing subcommand '$SUBCMD'; run it on stable LLVM (tools.env RUST_VERSION)" >&2
    exit 2
    ;;
esac

# Resolve target crate directory to check catch_unwind guardrails and locate Cargo.lock.
if [ -n "$MANIFEST_PATH" ]; then
  TARGET_DIR="$(cd "$(dirname "$MANIFEST_PATH")" 2>/dev/null && pwd || dirname "$MANIFEST_PATH")"
else
  TARGET_DIR="$(pwd)"
fi

if [ "${ALLOW_CATCH_UNWIND_CRANELIFT:-0}" != "1" ]; then
  case "$TARGET_DIR" in
    *"/runtime/http/rust"|*"/runtime/http/rust/"*|*"/runtime/versiongraph/rust"|*"/runtime/versiongraph/rust/"*|*"/runtime/versiongraph/rust-engine"|*"/runtime/versiongraph/rust-engine/"*|*"/runtime/versiongraph/python"|*"/runtime/versiongraph/python/"*)
      echo "cargo-cranelift: refusing $TARGET_DIR (contains catch_unwind panic-recovery tests or FFI/wasm archives; keep on stable LLVM, or set ALLOW_CATCH_UNWIND_CRANELIFT=1)" >&2
      exit 2
      ;;
  esac
fi

# Walk up from TARGET_DIR to find Cargo.lock so we only pin LLVM overrides for
# crates actually present in the lockfile (avoiding Cargo unused-spec warnings).
LOCK_DIR="$TARGET_DIR"
LOCK_FILE=""
while [ "$LOCK_DIR" != "/" ] && [ -n "$LOCK_DIR" ]; do
  if [ -f "$LOCK_DIR/Cargo.lock" ]; then
    LOCK_FILE="$LOCK_DIR/Cargo.lock"
    break
  fi
  PARENT="$(dirname "$LOCK_DIR")"
  if [ "$PARENT" = "$LOCK_DIR" ]; then
    break
  fi
  LOCK_DIR="$PARENT"
done

PIN_ARGS=()
PINNED_PKGS=()
if [ -n "${CARGO_CRANELIFT_LLVM_PACKAGES:-}" ]; then
  # Caller explicitly named packages to pin to LLVM (comma- or space-separated).
  for pkg in ${CARGO_CRANELIFT_LLVM_PACKAGES//,/ }; do
    [ -n "$pkg" ] || continue
    PINNED_PKGS+=("$pkg")
  done
elif [ -n "$LOCK_FILE" ]; then
  for pkg in "${LLVM_PIN_CANDIDATES[@]}"; do
    if grep -Fq "name = \"$pkg\"" "$LOCK_FILE"; then
      PINNED_PKGS+=("$pkg")
    fi
  done
fi

for pkg in "${PINNED_PKGS[@]+"${PINNED_PKGS[@]}"}"; do
  PIN_ARGS+=(--config "profile.dev.package.${pkg}.codegen-backend=\"llvm\"")
  PIN_ARGS+=(--config "profile.test.package.${pkg}.codegen-backend=\"llvm\"")
done

TEST_DEBUG="${CARGO_PROFILE_TEST_DEBUG:-0}"

# On aarch64, rustc_codegen_cranelift omits fp-armv8 from crate target-feature
# metadata even though AArch64 ABI always uses FP registers; silence the
# resulting spurious mixing-target-features warning from std/LLVM-pinned crates.
EXTRA_RUSTFLAGS="${RUSTFLAGS:-}"
EXTRA_RUSTDOCFLAGS="${RUSTDOCFLAGS:-}"
case "$(uname -m)" in
  arm64|aarch64)
    case " $EXTRA_RUSTFLAGS " in
      *"-Cunsafe-allow-abi-mismatch=target-feature"*) ;;
      *) EXTRA_RUSTFLAGS="${EXTRA_RUSTFLAGS:+$EXTRA_RUSTFLAGS }-Cunsafe-allow-abi-mismatch=target-feature" ;;
    esac
    case " $EXTRA_RUSTDOCFLAGS " in
      *"-Cunsafe-allow-abi-mismatch=target-feature"*) ;;
      *) EXTRA_RUSTDOCFLAGS="${EXTRA_RUSTDOCFLAGS:+$EXTRA_RUSTDOCFLAGS }-Cunsafe-allow-abi-mismatch=target-feature" ;;
    esac
    ;;
esac

if [ "$DRY_RUN" -eq 1 ]; then
  echo "RUSTUP_TOOLCHAIN=$TOOLCHAIN"
  echo "CARGO_UNSTABLE_CODEGEN_BACKEND=true"
  echo "CARGO_PROFILE_DEV_CODEGEN_BACKEND=cranelift"
  echo "CARGO_PROFILE_TEST_CODEGEN_BACKEND=cranelift"
  echo "CARGO_PROFILE_TEST_DEBUG=$TEST_DEBUG"
  [ -n "$EXTRA_RUSTFLAGS" ] && echo "RUSTFLAGS=$EXTRA_RUSTFLAGS"
  [ -n "$EXTRA_RUSTDOCFLAGS" ] && echo "RUSTDOCFLAGS=$EXTRA_RUSTDOCFLAGS"
  printf 'CMD: cargo'
  for a in "${PIN_ARGS[@]+"${PIN_ARGS[@]}"}" "$@"; do
    printf ' %q' "$a"
  done
  printf '\n'
  exit 0
fi

# Verify that the chosen toolchain and cranelift component are installed.
if ! rustup component list --toolchain "$TOOLCHAIN" --installed 2>/dev/null | grep -q '^rustc-codegen-cranelift'; then
  echo "cargo-cranelift: toolchain '$TOOLCHAIN' does not have rustc-codegen-cranelift-preview installed." >&2
  echo "Install it with: scripts/cargo-cranelift.sh --install" >&2
  echo "Or point RUST_CRANELIFT_TOOLCHAIN to an installed nightly carrying the component." >&2
  exit 1
fi

export RUSTUP_TOOLCHAIN="$TOOLCHAIN"
export CARGO_UNSTABLE_CODEGEN_BACKEND=true
export CARGO_PROFILE_DEV_CODEGEN_BACKEND=cranelift
export CARGO_PROFILE_TEST_CODEGEN_BACKEND=cranelift
export CARGO_PROFILE_TEST_DEBUG="$TEST_DEBUG"
if [ -n "$EXTRA_RUSTFLAGS" ]; then
  export RUSTFLAGS="$EXTRA_RUSTFLAGS"
fi
if [ -n "$EXTRA_RUSTDOCFLAGS" ]; then
  export RUSTDOCFLAGS="$EXTRA_RUSTDOCFLAGS"
fi

exec cargo "${PIN_ARGS[@]+"${PIN_ARGS[@]}"}" "$@"
