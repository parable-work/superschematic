# Multi-stage Dockerfile for superschematic-tasks-runner.
#
# Build from the repository root after generating the runner schemas:
#   superschematic build-all runtime/tasks-runner/schemas/services
#   docker build -f runtime/tasks-runner/rust/Dockerfile -t superschematic-tasks-runner:local .

FROM rust:1.99.0-bookworm AS builder

RUN apt-get update \
    && apt-get install -y --no-install-recommends pkg-config libssl-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src

# Copy local path dependencies required by runtime/tasks-runner/rust and its
# generated schema crates under runtime/tasks-runner/schemas/dist/.
COPY third_party/superscalar/crates/core third_party/superscalar/crates/core
COPY runtime/schema/rust runtime/schema/rust
COPY runtime/http/rust runtime/http/rust
COPY runtime/tasks/rust runtime/tasks/rust
COPY runtime/tasks-runner/schemas/dist runtime/tasks-runner/schemas/dist
COPY runtime/tasks-runner/rust runtime/tasks-runner/rust

WORKDIR /src/runtime/tasks-runner/rust
RUN cargo build --release --locked --bin superschematic-tasks-runner

FROM debian:bookworm-slim AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        git \
        gzip \
        libssl3 \
        tar \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 65532 --system runner \
    && useradd --uid 65532 --gid 65532 --system --home-dir /var/lib/tasks-runner --shell /usr/sbin/nologin runner \
    && mkdir -p /var/lib/tasks-runner \
    && chown 65532:65532 /var/lib/tasks-runner

COPY --from=builder /src/runtime/tasks-runner/rust/target/release/superschematic-tasks-runner /usr/local/bin/superschematic-tasks-runner

ENV TASKS_RUNNER_OUTPUT_STORE=/var/lib/tasks-runner \
    TASKS_RUNNER_LISTEN_ADDR=0.0.0.0:8080

USER 65532:65532
WORKDIR /var/lib/tasks-runner
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/superschematic-tasks-runner"]
