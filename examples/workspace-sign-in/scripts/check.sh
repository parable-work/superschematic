#!/usr/bin/env bash
# Check the schemas with no warning, generate the server, type-check the
# implementation, and sign people in at a Google the tests play, on a
# database of their own.
#
#   WORKSPACE_SIGN_IN_TEST_DATABASE_URL=postgres://... examples/workspace-sign-in/scripts/check.sh
#
# The variable names a Postgres on which its user may create a database.
# Needs what make setup stands up (the superscalar checkout and archive and
# the version-graph archive), the pinned Go, unless SUPERSCHEMATIC names a
# built superschematic, and bun. Installs pinned dependencies from the npm
# registry (bun install --frozen-lockfile). The go job of CI runs it in the
# full tier.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$(dirname "$SCRIPT_DIR")"
REPO_ROOT="$(cd "$EXAMPLE_DIR/../.." && pwd)"

[[ -n "${WORKSPACE_SIGN_IN_TEST_DATABASE_URL:-}" ]] || {
  echo "set WORKSPACE_SIGN_IN_TEST_DATABASE_URL to a Postgres where the tests may create a database" >&2
  exit 2
}

echo "==> build the HTTP runtime"
(cd "$REPO_ROOT/runtime/http/typescript" && bun install --frozen-lockfile >/dev/null && bun run build >/dev/null)

if [[ -z "${SUPERSCHEMATIC:-}" ]]; then
  echo "==> build superschematic"
  SUPERSCHEMATIC="$REPO_ROOT/bin/superschematic-core"
  if [[ -z "${CGO_LDFLAGS:-}" ]]; then
    CGO_LDFLAGS="$("$REPO_ROOT/scripts/superscalar-dep.sh" --print) $("$REPO_ROOT/scripts/versiongraph-archive.sh" --print)"
    export CGO_LDFLAGS
  fi
  (cd "$REPO_ROOT" && CGO_ENABLED=1 go build -o "$SUPERSCHEMATIC" ./internal/cmd/superschematic-core)
fi

cd "$EXAMPLE_DIR"
echo "==> check the schemas and the hand-written code"
"$SUPERSCHEMATIC" check --strict
"$SUPERSCHEMATIC" audit code --strict

echo "==> generate the server"
"$SUPERSCHEMATIC" build-all schemas/services

echo "==> install, type-check and sign in on Bun $(bun --version)"
(cd schemas/dist && bun install --frozen-lockfile)
cd typescript/people-api
bun run typecheck
bun run test

echo "workspace-sign-in: ok"
