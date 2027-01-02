#!/usr/bin/env bash
# Build the version-graph core's static archive for this host and stage it
# where the Go binding (runtime/versiongraph/go) links it:
# runtime/versiongraph/go/lib/<goos>_<goarch>/libsuperschematic_versiongraph.a.
#
# Go's build cache keys a cgo link on the LDFLAGS text, not on the archive's
# bytes, so a rebuilt archive would not relink a cached test binary. The script
# also writes the archive's SHA-256 into archive_stamp_<goos>_<goarch>.go in
# the binding (gitignored), which puts the archive's content into the
# package's build ID. superscalar's go/scripts/build_ffi.sh does the same.
#
# Usage:
#   scripts/versiongraph-archive.sh            # build and stage, print the -L flag
#   scripts/versiongraph-archive.sh --prebuilt # download it prebuilt and stage it
#   scripts/versiongraph-archive.sh --print    # print the -L flag only
#
# --prebuilt builds nothing and needs no Rust (D82): it downloads the
# archive the prebuilt-deps workflow built from these sources with
# RUST_VERSION, checks it against the manifest prebuilt.pin pins, and
# stages it and its stamp as a build does (scripts/prebuilt_deps.py).
# Without cargo on PATH, a run with no argument does the same.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/archive.sh
. "$ROOT/scripts/lib/archive.sh"

archive_main versiongraph runtime/versiongraph/rust libsuperschematic_versiongraph.a "versiongraph-archive" "$@"
