#!/usr/bin/env bash
# Build the behaviors' core's static archive for this host (D103) and stage
# it where the Go binding (runtime/rules/go) links it:
# runtime/rules/go/lib/<goos>_<goarch>/libsuperschematic_rules.a.
#
# The archive is superschematic-rules-wasm's native build, its staticlib:
# the core with every behavior ported so far, behind the JSON C ABI the
# wasm32 module @superschematic/rules loads exposes too
# (runtime/rules/go/include/superschematic_rules.h).
#
# Go's build cache keys a cgo link on the LDFLAGS text, not on the archive's
# bytes, so a rebuilt archive would not relink a cached test binary. The
# script also writes the archive's SHA-256 into archive_stamp_<goos>_<goarch>.go
# in the binding (gitignored), which puts the archive's content into the
# package's build ID, as scripts/versiongraph-archive.sh does.
#
# Usage:
#   scripts/rules-archive.sh            # build and stage, print the -L flag
#   scripts/rules-archive.sh --prebuilt # download it prebuilt and stage it
#   scripts/rules-archive.sh --print    # print the -L flag only
#   scripts/rules-archive.sh --crate <rules crate> --out <dir>
#                                       # stage a project's core (D103's step 5)
#
# --prebuilt builds nothing and needs no Rust (D82): it downloads the
# archive the prebuilt-deps workflow built from these sources with
# RUST_VERSION, checks it against the manifest prebuilt.pin pins, and
# stages it and its stamp as a build does (scripts/prebuilt_deps.py).
# Without cargo on PATH, a run with no argument does the same.
#
# Put the -L flag in CGO_LDFLAGS beside scripts/superscalar-dep.sh --print
# and scripts/versiongraph-archive.sh --print. Inside this checkout the binding finds the staged archive without
# it (its cgo_ldflags_<goos>_<goarch>.go name lib/<goos>_<goarch>).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/archive.sh
. "$ROOT/scripts/lib/archive.sh"

archive_main rules runtime/engine/rust/rules-wasm libsuperschematic_rules.a "rules-go" "$@"
