#!/usr/bin/env bash
# Build the desk: the runtime packages from this checkout, the code
# superschematic generates from its schemas, and the site.
#
#   examples/support-desk/scripts/build.sh
#
# Needs what make setup stands up (the superscalar checkout and archive and
# the version-graph archive), the pinned Go, unless SUPERSCHEMATIC names a
# built superschematic, bun, and cargo with the wasm32-unknown-unknown
# target, which builds the behaviors' core for WebAssembly
# (runtime/rules/typescript). Installs pinned dependencies from the npm
# registry (bun install --frozen-lockfile).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$(dirname "$SCRIPT_DIR")"
REPO_ROOT="$(cd "$EXAMPLE_DIR/../.." && pwd)"

echo "==> build the HTTP runtime and the behaviors' core"
for runtime in http rules; do
  (cd "$REPO_ROOT/runtime/$runtime/typescript" && bun install --frozen-lockfile >/dev/null && bun run build >/dev/null)
done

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
echo "==> check the schemas, which gives no warning"
found="$("$SUPERSCHEMATIC" check 2>&1)" || {
  echo "$found" >&2
  exit 1
}
echo "$found"
if grep -q "warning" <<<"$found"; then
  echo "check gave a warning" >&2
  exit 1
fi

echo "==> generate the server, the SDK and the site's config"
"$SUPERSCHEMATIC" build-all schemas/services

echo "==> install, type-check and build the site"
(cd schemas/dist && bun install --frozen-lockfile)
(cd web/desk-web && bun run build)
