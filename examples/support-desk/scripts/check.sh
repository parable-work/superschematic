#!/usr/bin/env bash
# Build the desk (scripts/build.sh), type-check its implementation, and run
# its tests: people, an import and an agent against the generated server
# through the generated SDK, on a database of the tests' own.
#
#   SUPPORT_DESK_TEST_DATABASE_URL=postgres://... examples/support-desk/scripts/check.sh
#
# The variable names a Postgres on which its user may create a database.
# Needs what scripts/build.sh says. The go job of CI runs it in the full
# tier.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$(dirname "$SCRIPT_DIR")"

[[ -n "${SUPPORT_DESK_TEST_DATABASE_URL:-}" ]] || {
  echo "set SUPPORT_DESK_TEST_DATABASE_URL to a Postgres where the tests may create a database" >&2
  exit 2
}

"$SCRIPT_DIR/build.sh"

cd typescript/desk-api
echo "==> type-check"
bun run typecheck

echo "==> end to end on Bun $(bun --version)"
bun run test

echo "support-desk: ok"
