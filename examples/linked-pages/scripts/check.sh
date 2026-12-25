#!/usr/bin/env bash
# Build the wiki (scripts/build.sh), type-check it, and run its test: its
# people in the web page's own editor and panels, over the generated SDK,
# against the server on a free port.
#
#   examples/linked-pages/scripts/check.sh
#
# Needs what scripts/build.sh says. The go job of CI runs it in the full
# tier.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$(dirname "$SCRIPT_DIR")"

"$SCRIPT_DIR/build.sh"

echo "==> type-check"
bun node_modules/typescript/bin/tsc --noEmit -p tsconfig.json

echo "==> end to end on Bun $(bun --version)"
bun test ./test

echo "linked-pages: ok"
