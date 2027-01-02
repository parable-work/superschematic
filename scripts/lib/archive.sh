# shellcheck shell=bash
# Shared Rust toolchain, target selection, and staging for the Go bindings.
# scripts/superscalar-dep.sh and the archive scripts set ROOT before sourcing
# this file. Each archive script prints only its -L flag on stdout.
# Keep this compatible with the Bash 3.2 shipped on macOS.

# archive_toolchain exports RUSTUP_TOOLCHAIN as tools.env's RUST_VERSION.
# Go binaries link superscalar's archive beside the version graph's and
# the behaviors' core's, and the standard libraries of two Rust
# releases both define rust_eh_personality: archives that different
# toolchains built do not link into one binary, so every one is built with
# this release, which overrides a checkout's own pin.
archive_toolchain() {
  RUSTUP_TOOLCHAIN="$(grep -E '^RUST_VERSION=' "$ROOT/tools.env" | cut -d= -f2)"
  export RUSTUP_TOOLCHAIN
}

# archive_target sets goos and goarch to the host's Go target.
archive_target() {
  goos="$(go env GOOS)"
  goarch="$(go env GOARCH)"
}

# archive_lib_dir prints the directory under a binding's directory that
# its cgo flags link the host's archive from: <dir>/lib/<goos>_<goarch>.
# archive_target runs first.
archive_lib_dir() {
  printf '%s\n' "$1/lib/${goos}_${goarch}"
}

# archive_superscalar_sources checks superscalar out when its core's sources
# are missing: the behaviors (rules-behaviors), a crate of the
# runtime/engine/rust workspace, read scalars through superscalar's core
# by path, so the checkout must be there, nothing of it built.
archive_superscalar_sources() {
  if [ ! -f "$ROOT/third_party/superscalar/crates/core/Cargo.toml" ]; then
    "$ROOT/scripts/superscalar-dep.sh" --checkout
  fi
}

# archive_tmp sets the variable it names to a new temporary file, removed
# when the script exits. It runs in the script's shell, not in a command
# substitution, so the trap it sets is the script's.
archive_tmp() {
  if [ -z "${ARCHIVE_TMPDIR:-}" ]; then
    ARCHIVE_TMPDIR="$(mktemp -d)"
    trap 'rm -rf "$ARCHIVE_TMPDIR"' EXIT
  fi
  printf -v "$1" '%s' "$(mktemp "$ARCHIVE_TMPDIR/tmp.XXXXXX")"
}

# archive_build <crate dir> [cargo flags...] builds a crate's release and
# sets ARCHIVE to the static library cargo built for the package whose
# manifest is the crate's, and PACKAGE to its library target's name. cargo
# names the archive in its artifact records, wherever CARGO_TARGET_DIR or a
# config puts the target directory. It fails when cargo reports none.
archive_build() {
  local crate="$1"
  shift
  local log
  archive_tmp log
  # "$@" with no flags expands to nothing under set -u on bash 3.2 too.
  cargo build --release ${1+"$@"} --manifest-path "$crate/Cargo.toml" \
    --message-format=json-render-diagnostics >"$log"
  ARCHIVE=""
  PACKAGE=""
  # The target name contains no spaces. Let read keep the rest of the line as the path.
  read -r PACKAGE ARCHIVE < <(python3 - "$log" "$crate/Cargo.toml" <<'PY'
import json, os, sys

manifest = os.path.realpath(sys.argv[2])
found = None
for line in open(sys.argv[1], encoding="utf-8"):
    try:
        message = json.loads(line)
    except ValueError:
        continue
    if message.get("reason") != "compiler-artifact":
        continue
    if os.path.realpath(message.get("manifest_path") or "") != manifest:
        continue
    if "staticlib" not in (message.get("target") or {}).get("kind", []):
        continue
    for path in message.get("filenames") or []:
        if path.endswith(".a"):
            found = (message["target"]["name"], path)
if found:
    print(found[0], found[1])
PY
  ) || true
  if [ -z "$ARCHIVE" ] || [ ! -f "$ARCHIVE" ]; then
    echo "cargo reported no static library for $crate" >&2
    exit 1
  fi
}

# archive_stage <archive> <dest> <name> copies an archive into dest as
# name, and sets DIGEST to the staged archive's SHA-256.
archive_stage() {
  mkdir -p "$2"
  cp "$1" "$2/$3"
  DIGEST="$(python3 -c 'import hashlib, sys; print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "$2/$3")"
}

# archive_stamp <file> writes its standard input to file, the Go source
# that holds a staged archive's digest. Go's build cache keys a cgo link on
# the LDFLAGS text, not on the archive's bytes, so a rebuilt archive would
# not relink a cached test binary; the stamp puts the archive's content
# into the package's build ID. It rewrites the file only on a change, so an
# unchanged archive keeps the cache warm.
archive_stamp() {
  local new
  archive_tmp new
  cat >"$new"
  if ! cmp -s "$new" "$1"; then
    cp "$new" "$1"
  fi
}

# archive_main <binding> <crate> <archive name> <prebuilt artifact or ""> [args...]
# The four Go bindings stage a native library and a target-specific stamp.
# Keep the link flag alone on stdout, including for --print and --prebuilt.
archive_main() {
  local binding="$1" crate="$ROOT/$2" filename="$3" artifact="$4"
  shift 4
  local go_dir="$ROOT/runtime/$binding/go" dest tags
  local family="${binding//-/_}" package="${binding//-/}"
  local prebuilt=0 project=0
  archive_target
  dest="$(archive_lib_dir "$go_dir")"

  case "${1:-}" in
    --print)
      printf '%s\n' "-L$dest"
      return
      ;;
    --prebuilt)
      if [ -z "$artifact" ]; then
        echo "$binding-archive: no prebuilt archive available" >&2
        return 2
      fi
      prebuilt=1
      ;;
    --crate)
      # A project supplies its own core (D103). Its output directory
      # replaces the stock library on the linker's search path.
      if [ "$binding" != rules ] || [ "$#" -ne 4 ] || [ "$3" != --out ]; then
        echo "usage: scripts/rules-archive.sh --crate <rules crate> --out <dir>" >&2
        return 2
      fi
      project=1
      crate="$(cd "$2" && pwd)"
      mkdir -p "$4"
      dest="$(cd "$4" && pwd)"
      ;;
    "") ;;
    *)
      echo "unknown argument: $1" >&2
      return 2
      ;;
  esac

  if [ "$prebuilt" = 0 ] && ! command -v cargo >/dev/null 2>&1; then
    if [ "$project" = 1 ] || [ -z "$artifact" ]; then
      echo "$binding-archive: cargo is not on PATH. Building ${1:-$binding} requires the Rust toolchain in tools.env" >&2
      return 1
    fi
    echo "$binding-archive: cargo is not on PATH, trying the prebuilt archive (D82)" >&2
    prebuilt=1
  fi
  if [ "$prebuilt" = 1 ]; then
    if [ "$binding" = rules-handler ] && ! grep -qE '^rules_handler_key=' "$ROOT/prebuilt.pin"; then
      echo "rules-handler-archive: no prebuilt archive of the handler is published yet (prebuilt.pin pins no rules_handler family)" >&2
      return 1
    fi
    python3 "$ROOT/scripts/prebuilt_deps.py" fetch "$family" --only "$artifact"
    printf '%s\n' "-L$dest"
    return
  fi

  archive_toolchain
  case "$binding" in
    rules|rules-handler) archive_superscalar_sources ;;
  esac
  if [ "$project" = 1 ]; then
    # Project crates manage their own lockfiles and link by a new -L
    # path. Leave the checkout's Go stamp alone.
    archive_build "$crate"
  else
    archive_build "$crate" --locked --lib
  fi
  archive_stage "$ARCHIVE" "$dest" "$filename"
  if [ "$project" = 0 ]; then
    tags="$goos && $goarch"
    if [ "$binding" = dataplane ]; then
      tags="dataplane_cgo && $tags"
    fi
    archive_stamp "$go_dir/archive_stamp_${goos}_${goarch}.go" <<EOF
//go:build ${tags}

package ${package}

// Code generated by scripts/${binding}-archive.sh. DO NOT EDIT.
//
// The SHA-256 of the static archive this package links. It changes when the
// archive changes, so the Go build cache cannot reuse a link against a stale
// one.
const archiveSHA256 = "${DIGEST}"
EOF
  fi
  echo "$binding archive ${DIGEST:0:12} staged under $dest" >&2
  printf '%s\n' "-L$dest"
}
