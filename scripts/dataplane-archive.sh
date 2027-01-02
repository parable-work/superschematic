#!/usr/bin/env bash
# Build the Cranelift data-plane static archive for this host and stage it
# where the Go CGO binding (runtime/dataplane/go) links it:
# runtime/dataplane/go/lib/<goos>_<goarch>/libsuperschematic_dataplane_jit.a.
#
# Also writes a SHA-256 stamp file (gitignored) so Go's build cache invalidates
# whenever the static archive changes.
#
# Usage:
#   scripts/dataplane-archive.sh          # build and stage, print the -L flag
#   scripts/dataplane-archive.sh --print  # print the -L flag only
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/archive.sh
. "$ROOT/scripts/lib/archive.sh"

archive_main dataplane runtime/dataplane/rust libsuperschematic_dataplane_jit.a "" "$@"
