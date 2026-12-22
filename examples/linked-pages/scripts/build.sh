#!/usr/bin/env bash
# Build the wiki: the packages it imports from this checkout, the code
# superschematic generates from its schemas, and the web page's script.
#
#   examples/linked-pages/scripts/build.sh
#
# Needs what make setup stands up (the superscalar checkout and archive and
# the version-graph archive), the pinned Go, unless SUPERSCHEMATIC names a
# built superschematic, bun, and cargo with the wasm32-unknown-unknown
# target, which builds the behaviors' core for WebAssembly
# (runtime/rules/typescript). Installs the packages' pinned dependencies
# from the npm registry (bun install --frozen-lockfile).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$(dirname "$SCRIPT_DIR")"
REPO_ROOT="$(cd "$EXAMPLE_DIR/../.." && pwd)"

echo "==> build the HTTP runtime, the behaviors' core and the rich text package"
for runtime in http rules richtext; do
  (cd "$REPO_ROOT/runtime/$runtime/typescript" && bun install --frozen-lockfile >/dev/null && bun run build >/dev/null)
done

if [[ -z "${SUPERSCHEMATIC:-}" ]]; then
  echo "==> build superschematic"
  SUPERSCHEMATIC="$EXAMPLE_DIR/node_modules/.bin/superschematic"
  if [[ -z "${CGO_LDFLAGS:-}" ]]; then
    CGO_LDFLAGS="$("$REPO_ROOT/scripts/superscalar-dep.sh" --print) $("$REPO_ROOT/scripts/versiongraph-archive.sh" --print)"
    export CGO_LDFLAGS
  fi
  (cd "$REPO_ROOT" && CGO_ENABLED=1 go build -o "$SUPERSCHEMATIC" ./internal/cmd/superschematic-core)
fi

cd "$EXAMPLE_DIR"
echo "==> generate the server, the repositories and the SDK"
"$SUPERSCHEMATIC" build-all schemas/services

echo "==> link the packages into the example"
"$SCRIPT_DIR/link.sh"

echo "==> bundle the web page's script"
bun scripts/web.ts
