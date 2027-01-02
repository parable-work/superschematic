#!/usr/bin/env bash
# Build development mode's handler's static archive for this host (D117)
# and stage it where the Go library (runtime/rules-handler/go) links it:
# runtime/rules-handler/go/lib/<goos>_<goarch>/libsuperschematic_rules_handler.a.
#
# The archive is superschematic-rules-handler-wasm's native build, its
# staticlib: the handler over the core with every behavior ported so far,
# behind the JSON C ABI the wasm32 module @superschematic/rules-handler
# loads exposes too (runtime/rules-handler/go/include/superschematic_rules_handler.h).
#
# Go's build cache keys a cgo link on the LDFLAGS text, not on the archive's
# bytes, so a rebuilt archive would not relink a cached test binary. The
# script also writes the archive's SHA-256 into archive_stamp_<goos>_<goarch>.go
# in the library (gitignored), which puts the archive's content into the
# package's build ID, as scripts/rules-archive.sh does.
#
# Usage:
#   scripts/rules-handler-archive.sh            # build and stage, print the -L flag
#   scripts/rules-handler-archive.sh --prebuilt # download it prebuilt (not published yet)
#   scripts/rules-handler-archive.sh --print    # print the -L flag only
#
# No prebuilt archive is published yet: prebuilt.pin pins no rules_handler
# family, so --prebuilt, and a run with no argument without cargo on PATH,
# fail and say so (D82 is the plan for it).
#
# Put the -L flag in CGO_LDFLAGS beside the other archives' --print. Inside
# this checkout the library finds the staged archive without it (its
# cgo_ldflags_<goos>_<goarch>.go name lib/<goos>_<goarch>).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/archive.sh
. "$ROOT/scripts/lib/archive.sh"

archive_main rules-handler runtime/engine/rust/rules-handler-wasm libsuperschematic_rules_handler.a "rules-handler-go" "$@"
