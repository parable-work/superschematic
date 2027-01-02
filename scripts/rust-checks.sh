#!/usr/bin/env bash
# The Rust checks shared by Make and CI. A group is one independently
# scheduled CI step. Keep its database and service settings in the caller.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
case "${1:-}" in
  http)
    cd runtime/http/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo clippy --all-targets --features serde_json/arbitrary_precision,serde_json/preserve_order -- -D warnings
    cargo test
    cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
    cargo clippy --all-targets --features http-client -- -D warnings
    cargo test --features http-client
    cargo clippy --all-targets --features identity -- -D warnings
    cargo clippy --all-targets --features identity-postgres,identity-sqlite -- -D warnings
    cargo test --features identity-postgres,identity-sqlite
    cargo clippy --all-targets --features postgres -- -D warnings
    cargo clippy --all-targets --features postgres,identity-postgres,identity-sqlite -- -D warnings
    cargo test --features postgres,identity-postgres,identity-sqlite
    cargo clippy --all-targets --features logging -- -D warnings
    cargo test --features logging
    cargo clippy --all-targets --features postgres,logging -- -D warnings
    cargo test --features postgres,logging
    ;;
  http-stores)
    cd runtime/http/rust
    cargo clippy --all-targets --features gcs -- -D warnings
    cargo test --features gcs
    cargo clippy --all-targets --features gcs,postgres,logging -- -D warnings
    cargo clippy --all-targets --features bucket-local -- -D warnings
    cargo test --features bucket-local
    cargo clippy --all-targets --features bucket-all,postgres,logging -- -D warnings
    cargo test --features bucket-all
    cargo clippy --all-targets --features memorystore-redis -- -D warnings
    cargo test --features memorystore-redis
    cargo clippy --all-targets --features memorystore-redis,postgres,logging -- -D warnings
    cargo clippy --all-targets --features memorystore-redis,otel -- -D warnings
    cargo test --features memorystore-redis,otel --test memorystore_redis
    cargo clippy --all-targets --features otel -- -D warnings
    cargo test --features otel
    cargo clippy --all-targets --features postgres,otel -- -D warnings
    cargo test --features postgres,otel
    cargo clippy --all-targets --features sqlite -- -D warnings
    cargo test --features sqlite
    cargo clippy --all-targets --features postgres,sqlite,logging -- -D warnings
    cargo test --features postgres,sqlite,logging
    cargo clippy --all-targets --features sqlite,logging,otel -- -D warnings
    ;;
  schema)
    cd runtime/schema/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo test
    cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
    ;;
  tasks)
    cd runtime/tasks/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo clippy --all-targets --features serde_json/arbitrary_precision,serde_json/preserve_order -- -D warnings
    cargo test
    cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
    ;;
  tasks-runner)
    cd runtime/tasks-runner/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo test
    ;;
  dataplane)
    cd runtime/dataplane/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo clippy --all-targets --no-default-features -- -D warnings
    cargo clippy --all-targets --no-default-features --features arrow -- -D warnings
    cargo clippy --all-targets --no-default-features --features aot -- -D warnings
    cargo clippy --all-targets --no-default-features --features ffi -- -D warnings
    cargo clippy --all-targets --features serde_json/arbitrary_precision,serde_json/preserve_order -- -D warnings
    cargo test
    cargo test --no-default-features
    cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
    ;;
  migrate)
    cd runtime/migrate/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo test
    ;;
  versiongraph)
    cd runtime/versiongraph/rust
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo clippy --all-targets --no-default-features -- -D warnings
    cargo clippy --target wasm32-unknown-unknown -- -D warnings
    cargo test
    cargo test --no-default-features
    cargo test --features serde_json/preserve_order
    ;;
  versiongraph-python)
    cd runtime/versiongraph/python
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo test
    ;;
  versiongraph-lint)
    cd runtime/versiongraph/rust-engine
    cargo fmt --check
    cargo clippy --all-targets -- -D warnings
    cargo clippy --all-targets --all-features -- -D warnings
    cargo clippy --no-default-features -- -D warnings
    cargo clippy --no-default-features --features rusqlite -- -D warnings
    ;;
  versiongraph-sqlite)
    cd runtime/versiongraph/rust-engine
    cargo test --features rusqlite
    ;;
  versiongraph-ordered)
    cd runtime/versiongraph/rust-engine
    cargo test --features rusqlite,serde_json/preserve_order
    ;;
  rules-lint)
    cd runtime/engine/rust
    cargo fmt --all --check
    cargo clippy --workspace --all-targets --all-features -- -D warnings
    cargo clippy --workspace --all-targets -- -D warnings
    cargo clippy --workspace --all-targets --no-default-features -- -D warnings
    cargo clippy --workspace --all-targets --features superschematic-rules-adapter/sqlite -- -D warnings
    cargo clippy --workspace --all-targets --features superschematic-rules-adapter/postgres,superschematic-rules-dev/postgres,superschematic-rules-runtime/postgres -- -D warnings
    cargo clippy --workspace --all-targets --features superschematic-rules-dev/server -- -D warnings
    cargo check -p superschematic-rules-behaviors -p superschematic-rules-handler --target wasm32-unknown-unknown --features jit
    ;;
  *)
    echo "unknown Rust check group '${1:-}'" >&2
    exit 2
    ;;
esac
