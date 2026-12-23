#!/usr/bin/env bash
# Put the packages the wiki imports into its node_modules, from this
# checkout, until they are published.
#
#   examples/linked-pages/scripts/link.sh
#
# scripts/build.sh runs it, once it has built them. The editor's libraries
# (Tiptap, ProseMirror and Loro) come from the install of
# @superschematic/richtext, so that the page holds one copy of each: an
# editor breaks with two.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLE_DIR="$(dirname "$SCRIPT_DIR")"
REPO_ROOT="$(cd "$EXAMPLE_DIR/../.." && pwd)"
HTTP_RUNTIME="$REPO_ROOT/runtime/http/typescript"
RULES="$REPO_ROOT/runtime/rules/typescript"
RICHTEXT="$REPO_ROOT/runtime/richtext/typescript"
DIST="$EXAMPLE_DIR/schemas/dist"

link() {
  if [[ ! -e "$1" ]]; then
    echo "link.sh: $1 is missing; run scripts/build.sh" >&2
    exit 1
  fi
  mkdir -p "$(dirname "$EXAMPLE_DIR/node_modules/$2")"
  rm -rf "${EXAMPLE_DIR:?}/node_modules/$2"
  ln -s "$1" "$EXAMPLE_DIR/node_modules/$2"
}

link "$HTTP_RUNTIME" @superschematic/http-runtime
link "$RULES" @superschematic/rules
link "$RICHTEXT" @superschematic/richtext
link "$REPO_ROOT/third_party/superscalar/bindings/typescript" superscalar
link "$REPO_ROOT/third_party/superscalar/bindings/typescript/node_modules/js-yaml" js-yaml
link "$HTTP_RUNTIME/node_modules/hono" hono
for package in @tiptap/core @tiptap/pm loro-crdt prosemirror-view happy-dom typescript @types/bun; do
  link "$RICHTEXT/node_modules/$package" "$package"
done

link "$DIST/types/typescript/wiki-db" @schemas/wiki-db-types
link "$DIST/types/typescript/wiki-api" @schemas/wiki-api-types
link "$DIST/api/wiki-api" @schemas/wiki-api-api
link "$DIST/sdk/typescript/wiki-api" @schemas/wiki-api-sdk
