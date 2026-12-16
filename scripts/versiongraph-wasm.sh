#!/usr/bin/env bash
# Stage the version-graph core for go:embed. The browser and Go use the
# same wasm32 build, including the same verified prebuilt without Rust.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/archive.sh
. "$ROOT/scripts/lib/archive.sh"
VG="$ROOT/runtime/versiongraph"
NAME=superschematic_versiongraph.wasm

case "${1:-}" in
  ""|--prebuilt) ;;
  *) echo "usage: scripts/versiongraph-wasm.sh [--prebuilt]" >&2; exit 2 ;;
esac

if [ "${1:-}" = "--prebuilt" ] || ! command -v cargo >/dev/null 2>&1; then
  python3 "$ROOT/scripts/prebuilt_deps.py" fetch versiongraph --only versiongraph-wasm
  built="$VG/typescript/prebuilt/$NAME"
else
  archive_toolchain
  # Cargo writes the cdylib beside the staticlib, even with a custom target directory.
  archive_build "$VG/rust" --locked --target wasm32-unknown-unknown
  built="${ARCHIVE%/*}/$NAME"
fi

# A concurrent go build must never embed a partial module.
mkdir -p "$VG/go/lib"
if ! cmp -s "$built" "$VG/go/lib/$NAME"; then
  tmp="$(mktemp "$VG/go/lib/.wasm.XXXXXX")"
  cp "$built" "$tmp"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$VG/go/lib/$NAME"
fi
