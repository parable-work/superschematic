# superschematic (the schema compiler). Convenience targets for the Go
# modules, the installed binary, the TypeScript authoring packages, the
# schema runtimes, the TypeScript and Rust http runtimes, the version-graph
# core and the behaviors' core.
# Mirrors the CI workflow gates (.github/workflows/ci.yml).
#
#   make setup && make all

# Pins are tools.env (Go, Node, Bun, Python, uv, Rust, golangci-lint) and
# superscalar.pin (the superscalar commit). Both are read here and by CI,
# never inlined.
include tools.env
export GOTOOLCHAIN := go$(GO_VERSION)

# Every crate declares RUST_VERSION as its rust-version, so every cargo run
# here uses that toolchain, whatever rustup's default is, unless
# RUSTUP_TOOLCHAIN already names one: cargo's own, and maturin's when uv
# builds the Python binding. The two archive scripts set it to RUST_VERSION
# regardless (scripts/lib/archive.sh says why).
export RUSTUP_TOOLCHAIN ?= $(RUST_VERSION)

# The Go binding of superscalar is cgo against a static archive that
# scripts/superscalar-dep.sh builds under third_party/superscalar. Every go
# command that links a scalar-dependent package needs this in CGO_LDFLAGS.
# The version-graph binding (runtime/versiongraph/go) links the core's static
# archive, which scripts/versiongraph-archive.sh (make versiongraph) stages,
# and the behaviors' core's (runtime/rules/go, D103) its own, which
# scripts/rules-archive.sh (make rules-archive) stages.
export CGO_LDFLAGS := $(shell scripts/superscalar-dep.sh --print) $(shell scripts/versiongraph-archive.sh --print) $(shell scripts/rules-archive.sh --print)

GO_MODULES := . ir runtime/schema/go runtime/http/go runtime/versiongraph/go runtime/rules/go runtime/rules-handler/go runtime/formulas/go runtime/migrate/go extensions/gcp extensions/gke extensions/cloudflare extensions/tailscale extensions/embedded extensions/resolvers extensions/keyauth extensions/lake extensions/oidc extensions/kubernetes extensions/workerd extensions/pulumi extensions/topcoat cmd/superschematic cmd/superschematic-net-tailscale

# Two programs, one CLI (docs/stack-model.md, section 13). BIN is the binary
# a release ships and a user installs: cmd/superschematic, a Go module of its
# own, which links the core and the official extensions. CORE_BIN is the core
# with no extension linked, internal/cmd/superschematic-core in the root
# module; it is never shipped. cli-smoke runs it to prove the core works
# alone, and behaviors runs it because it needs only the core.
BIN := bin/superschematic
CORE_BIN := bin/superschematic-core

# build-all keys its cache on a hash of this binary. -trimpath drops the
# checkout's absolute source paths, and -buildvcs=false drops the revision,
# time and dirty bit Go stamps when the checkout's .git is a directory, so a
# commit or an edit that changes no Go source leaves the binary, and its
# cache entries, as they were. release.yml builds with the same two flags.
GO_BUILD_FLAGS := -trimpath -buildvcs=false

.PHONY: all setup build cli simulator test lint fmt vet go-build go-test go-vet go-fmt-check go-lint map-walk-check \
        go-goldens catalog-check schema-file-types schema-file-types-check behavior-config-types behavior-config-types-check \
        behaviors behaviors-check formulas-engine formulas-engine-check \
        gcp-schemas gcp-schemas-check cloudflare-schemas cloudflare-schemas-check tailscale-schemas tailscale-schemas-check kubernetes-schemas kubernetes-schemas-check generic-schemas generic-schemas-check ts python rust rust-fast-dev rules-rust \
        link-check rules-archive rules-handler-archive dataplane-archive \
        versiongraph versiongraph-wasm versiongraph-scenarios versiongraph-scenarios-ts versiongraph-scenarios-rust \
        versiongraph-scenarios-python docs cli-smoke example-migrations example-linked-pages example-support-desk example-webhook-endpoints example-workspace-sign-in scrub versions clean

all: build test lint

# Check out and build the superscalar dependency (Go static archive and
# TypeScript binding, with its browser and workerd builds over the
# WebAssembly core). Needs git, a Rust toolchain, bun and node; it adds the
# wasm32 target and installs wasm-pack at WASM_PACK_VERSION when missing.
setup:
	rustup target add wasm32-unknown-unknown --toolchain $(RUST_VERSION)
	@wasm-pack --version 2>/dev/null | grep -qx 'wasm-pack $(WASM_PACK_VERSION)' || cargo install wasm-pack --version $(WASM_PACK_VERSION) --locked
	scripts/superscalar-dep.sh
	scripts/versiongraph-archive.sh
	cd packages && bun install
	cd runtime/schema/typescript && bun install
	cd runtime/http/typescript && bun install
	cd runtime/versiongraph/typescript && bun install
	cd runtime/rules/typescript && bun install
	cd runtime/formulas/typescript && bun install
	cd runtime/richtext/typescript && bun install
	cd runtime/rules-handler/typescript && bun install
	cd runtime/schema/python && uv sync
	cd runtime/versiongraph/python && uv sync

build: go-build $(BIN) simulator

# The CLI can also run scenarios with the Rust reference host.
simulator:
	mkdir -p bin
	cd runtime/engine/rust && cargo build --locked -p superschematic-rules-testkit --bin superschematic-simulate && \
		install -m 0755 "$${CARGO_TARGET_DIR:-target}/debug/superschematic-simulate" "$(CURDIR)/bin/superschematic-simulate"

# The CLI alone, for a checkout without Rust (D82): bin/superschematic and
# the migration runner bin/superschematic-migrate, over superscalar's static
# archive, the one thing the CLI links, which scripts/superscalar-dep.sh
# --archive builds, or downloads prebuilt where cargo is missing. The
# migration runner needs no cgo.
cli:
	scripts/superscalar-dep.sh --archive >/dev/null
	cd cmd/superschematic && go build $(GO_BUILD_FLAGS) -o $(CURDIR)/$(BIN) .
	cd runtime/migrate/go && CGO_ENABLED=0 go build $(GO_BUILD_FLAGS) -o $(CURDIR)/bin/superschematic-migrate ./cmd/superschematic-migrate

$(BIN): FORCE
	cd cmd/superschematic && go build $(GO_BUILD_FLAGS) -o $(CURDIR)/$(BIN) .

$(CORE_BIN): FORCE
	go build $(GO_BUILD_FLAGS) -o $(CORE_BIN) ./internal/cmd/superschematic-core

FORCE:

go-build: versiongraph rules-archive rules-handler-archive
	@for m in $(GO_MODULES); do echo "==> go build $$m"; (cd $$m && go build ./...) || exit 1; done

go-vet:
	@for m in $(GO_MODULES); do echo "==> go vet $$m"; (cd $$m && go vet ./...) || exit 1; done

go-test: versiongraph rules-archive rules-handler-archive
	@for m in $(GO_MODULES); do echo "==> go test $$m"; (cd $$m && go test -count=1 ./...) || exit 1; done

go-fmt-check:
	@out="$$(gofmt -l $$(git ls-files '*.go'))"; \
	if [ -n "$$out" ]; then echo "gofmt: files need formatting:"; echo "$$out"; exit 1; fi

go-lint:
	@for m in $(GO_MODULES); do echo "==> golangci-lint $$m"; (cd $$m && golangci-lint run ./...) || exit 1; done

# Early-exit map walks and unsorted map-order appends in the compiler and IR
# modules (D94, #671). CI runs this in the go-lint job.
map-walk-check:
	go run ./internal/tools/mapwalkcheck

# Rewrite every golden file from the generators, and the schema-file JSON
# Schema and TypeScript types. Review the diff by eye. Each package's tests
# run from the Go module that holds it, with an hour each: with the
# TypeScript gates on, extensions/topcoat's alone outrun go test's ten
# minutes.
go-goldens: schema-file-types behavior-config-types
	@for p in $$(grep -rl 'flag.Bool("update"' --include='*_test.go' . | grep -v '^./third_party/' | xargs -n1 dirname | sort -u); do \
		p=./$${p#./}; m=$$p; while [ ! -f $$m/go.mod ]; do m=$$(dirname $$m); done; \
		(cd $$m && go test -count=1 -timeout 60m .$${p#$$m} -update) || exit 1; done

# The TypeScript and Python scalar catalogs are written from the superscalar
# Go package, the TypeScript one with each scalar's value class from the
# graph descriptor's rule, and the docs' scalar page with the table
# `superschematic catalog scalars` prints. CI fails when a committed
# catalog differs.
catalog-check:
	go run ./internal/tools/scalarcatalog -check

# The schema-file JSON Schema and TypeScript types in ir/typescript are
# written from the IR structs. CI fails when a committed file differs.
schema-file-types:
	go run ./internal/tools/schemafiletypes

schema-file-types-check:
	go run ./internal/tools/schemafiletypes -check

# packages/schema/src/behavior-config-schemas.ts, each engine behavior's
# configSchema as a TypeScript type, is written from the core's behavior
# declarations (registry/behaviors), and behavior-config.typecheck.ts
# holds behavior.ts's config types to it. CI fails when the committed file
# differs.
behavior-config-types:
	go run ./internal/tools/behaviorconfigtypes

behavior-config-types-check:
	go run ./internal/tools/behaviorconfigtypes -check

# The gcp target's pinned provider schemas (extensions/gcp/schemas) are
# extracted from the pulumi-gcp release extensions/gcp/schemas/pulumi-gcp.json
# pins, whose upstream files are fetched once into the user cache. CI fails
# when a committed file differs. Move the pin with
# `cd extensions/gcp && go run ./internal/tools/providerschemas -version X.Y.Z`
# and update gcp.ProviderVersion to match.
gcp-schemas:
	cd extensions/gcp && go run ./internal/tools/providerschemas

gcp-schemas-check:
	cd extensions/gcp && go run ./internal/tools/providerschemas -check

# The Cloudflare extension's pinned provider schemas (extensions/cloudflare/
# schemas), from the pulumi-cloudflare release its pulumi-cloudflare.json
# pins, by the same tool (stack/providerschema/pintool). Move the pin with
# `cd extensions/cloudflare && go run ./internal/tools/providerschemas
# -version X.Y.Z` and update cloudflare.ProviderVersion to match.
cloudflare-schemas:
	cd extensions/cloudflare && go run ./internal/tools/providerschemas

cloudflare-schemas-check:
	cd extensions/cloudflare && go run ./internal/tools/providerschemas -check

# The Tailscale extension's pinned provider schemas (extensions/tailscale/
# schemas), from the pulumi-tailscale release its pulumi-tailscale.json pins.
tailscale-schemas:
	cd extensions/tailscale && go run ./internal/tools/providerschemas

tailscale-schemas-check:
	cd extensions/tailscale && go run ./internal/tools/providerschemas -check

# The kubernetes target's pinned provider schemas (extensions/kubernetes/
# schemas), from the pulumi-kubernetes release its pulumi-kubernetes.json
# pins. The provider is native, so the pin fetches schema.json alone. Move
# the pin with `cd extensions/kubernetes && go run
# ./internal/tools/providerschemas -version X.Y.Z` and update
# kubernetes.ProviderVersion to match.
kubernetes-schemas:
	cd extensions/kubernetes && go run ./internal/tools/providerschemas

kubernetes-schemas-check:
	cd extensions/kubernetes && go run ./internal/tools/providerschemas -check

# The core's generic connector's pinned provider schema (internal/stack/
# generic/schemas, D63), from the pulumi-tls release its pulumi-tls.json
# pins, by the same tool, from the root module. Move the pin with
# `go run ./internal/tools/providerschemas -version X.Y.Z` and update
# generic.ProviderVersion to match.
generic-schemas:
	go run ./internal/tools/providerschemas

generic-schemas-check:
	go run ./internal/tools/providerschemas -check

# The core's behaviors a class declares (D103) derive their declarations
# from it (registry/behaviors/<name>.behavior.ts, read by the
# TypeScript reader, behaviorclasses), which needs superscalar's checkout
# in third_party, and so does acme.Rating, the acme example's declarative
# behavior (examples/acme-schematic/ext/rating.behavior.ts, D103's step
# 5), whose rating.behavior.json the extension embeds. Then the behaviors'
# core (rules-behaviors) implements the core's behaviors over a copy of each
# declaration (registry/behaviors), which the core with no
# extension linked writes into the crate, every core behavior's at once
# (D103, #587): each behavior embeds its copy with include_str!. The
# engine's crates, which carried their own packages' copies, are gone. CI
# fails when a committed copy differs.
RULES_RUST_DECLARATIONS := runtime/engine/rust/rules-behaviors/declarations

behaviors:
	go run ./internal/tools/behaviorclasses
	go run ./internal/tools/behaviorclasses examples/acme-schematic/ext
	go run ./internal/cmd/superschematic-core behaviors --out $(RULES_RUST_DECLARATIONS)
	go run ./internal/tools/behaviorconfigtypes

behaviors-check:
	go run ./internal/tools/behaviorclasses -check
	go run ./internal/tools/behaviorclasses -check examples/acme-schematic/ext
	go run ./internal/cmd/superschematic-core behaviors --out $(RULES_RUST_DECLARATIONS) --check

# The engine every evaluator of a formula's source runs (#1314), which a tool
# of runtime/engine/rust/formulas makes from the module quickjs-wasi ships
# at the version runtime/formulas/typescript pins. CI fails when the
# committed file is not what the tool makes.
FORMULAS_ENGINE := cd runtime/formulas/typescript && bun install --frozen-lockfile \
	&& cd ../../engine/rust && cargo run --locked -p superschematic-formulas --features engine-tool \
	--bin superschematic-formulas-engine -- ../../formulas/typescript/node_modules/quickjs-wasi/quickjs.wasm

formulas-engine:
	$(FORMULAS_ENGINE)

formulas-engine-check:
	$(FORMULAS_ENGINE) --check

ts:
	cd packages && bun install --frozen-lockfile && bun run typecheck && bun test
	cd runtime/schema/typescript && bun install --frozen-lockfile && bun run typecheck && bun run build && bun run test
	cd runtime/rules/typescript && bun install --frozen-lockfile && bun run typecheck && bun run test
	cd runtime/formulas/typescript && bun install --frozen-lockfile && bun run typecheck && bun run test
	cd runtime/richtext/typescript && bun install --frozen-lockfile && bun run typecheck && bun run test
	cd runtime/rules-handler/typescript && bun install --frozen-lockfile && bun run typecheck && bun run test
	cd runtime/http/typescript && bun install --frozen-lockfile && bun run build && bun run test
	cd runtime/versiongraph/typescript && bun install --frozen-lockfile && bun run typecheck && bun run test
	examples/engine-notes/scripts/check.sh
	examples/engine-jobs/scripts/check.sh
	examples/runtime-providers/scripts/check.sh

# The schema runtime's tests run under the default Python and under 3.9, the
# floor its pyproject.toml declares. The version-graph core's Python binding: cargo test runs the binding's own
# unit tests, uv builds the PyO3 extension with maturin into the package's
# environment, then pytest runs every core vector through it and the
# engine's tests that need no database, under the default Python and under
# 3.9, the floor its pyproject.toml declares. The Postgres tests skip here;
# versiongraph-scenarios-python runs them.
python:
	cd runtime/schema/python && uv run pytest -q && uv run --python 3.9 --isolated pytest -q
	cd runtime/versiongraph/python && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& cargo test && uv run pytest -q && uv run --python 3.9 --isolated pytest -q

# The version-graph crates' tests run again with serde_json's preserve_order
# on, which superscalar turns on and Cargo unifies into every crate of a
# build that uses it: a content hash and a canonical row must not depend on
# the order a serde_json map keeps. The Rust engine's tests run with its
# rusqlite feature on, so its SQLite adapter's tests and scenario pass run
# too, and its lints run with and without each of its features. The schema
# runtime's run again with arbitrary_precision too, which superscalar's
# default lossless-json feature turns on: an error map and a number check
# must not depend on either. The http runtime's run again with its optional
# http-client feature, with its identity features, whose store and route
# tests run on SQLite (and on the
# Postgres SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL names, when it is set),
# and with a stack server's features (D57): postgres, whose tests run on the
# Postgres SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL names, when it is set,
# logging, and the two at once, as a worker runs (D65); and gcs, a bucket on
# GCS (D54), whose tests run against fakes, and against the fake-gcs-server
# SUPERSCHEMATIC_TEST_GCS_EMULATOR names, when it is set, and beside a
# worker's two, as a worker with a bucket builds; bucket-local and bucket-all,
# a bucket on a directory, S3 or Azure (#1088), whose tests run on a temporary
# directory, and on the S3-compatible store and the Azurite
# SUPERSCHEMATIC_TEST_S3_ENDPOINT and SUPERSCHEMATIC_TEST_AZURE_ENDPOINT
# name, when they are set; memorystore-redis, a memory
# store on Redis (D75), whose tests run on the Valkey
# SUPERSCHEMATIC_TEST_MEMORY_STORE names, when it is set, beside a worker's
# two, and with otel, which alone builds the tests of the metrics the store
# records; and otel, a deployable's
# trace export (D67), alone and with postgres, as a worker builds it. The
# migration runner an embedded environment's binary carries (D116,
# runtime/migrate/rust) runs its tests beside the Go runner's binary, which
# this builds first: each continues a file the other migrated.
rust:
	cd runtime/http/rust && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& cargo clippy --all-targets --features serde_json/arbitrary_precision,serde_json/preserve_order -- -D warnings \
		&& cargo test && cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order \
		&& cargo clippy --all-targets --features http-client -- -D warnings && cargo test --features http-client \
		&& cargo clippy --all-targets --features identity -- -D warnings \
		&& cargo clippy --all-targets --features identity-postgres,identity-sqlite -- -D warnings \
		&& cargo test --features identity-postgres,identity-sqlite \
		&& cargo clippy --all-targets --features postgres -- -D warnings \
		&& cargo clippy --all-targets --features postgres,identity-postgres,identity-sqlite -- -D warnings \
		&& cargo test --features postgres,identity-postgres,identity-sqlite \
		&& cargo clippy --all-targets --features logging -- -D warnings && cargo test --features logging \
		&& cargo clippy --all-targets --features postgres,logging -- -D warnings \
		&& cargo test --features postgres,logging \
		&& cargo clippy --all-targets --features gcs -- -D warnings && cargo test --features gcs \
		&& cargo clippy --all-targets --features gcs,postgres,logging -- -D warnings \
		&& cargo clippy --all-targets --features bucket-local -- -D warnings \
		&& cargo test --features bucket-local \
		&& cargo clippy --all-targets --features bucket-all,postgres,logging -- -D warnings \
		&& cargo test --features bucket-all \
		&& cargo clippy --all-targets --features memorystore-redis -- -D warnings \
		&& cargo test --features memorystore-redis \
		&& cargo clippy --all-targets --features memorystore-redis,postgres,logging -- -D warnings \
		&& cargo clippy --all-targets --features memorystore-redis,otel -- -D warnings \
		&& cargo test --features memorystore-redis,otel --test memorystore_redis \
		&& cargo clippy --all-targets --features otel -- -D warnings && cargo test --features otel \
		&& cargo clippy --all-targets --features postgres,otel -- -D warnings \
		&& cargo test --features postgres,otel \
		&& cargo clippy --all-targets --features sqlite -- -D warnings && cargo test --features sqlite \
		&& cargo clippy --all-targets --features postgres,sqlite,logging -- -D warnings \
		&& cargo test --features postgres,sqlite,logging \
		&& cargo clippy --all-targets --features sqlite,logging,otel -- -D warnings
	cd runtime/schema/rust && cargo fmt --check && cargo clippy --all-targets -- -D warnings && cargo test \
		&& cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
	cd runtime/tasks/rust && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& cargo clippy --all-targets --features serde_json/arbitrary_precision,serde_json/preserve_order -- -D warnings \
		&& cargo test && cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
	$(MAKE) cli
	./$(BIN) build-all runtime/tasks-runner/schemas/services
	cd runtime/tasks-runner/rust && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& cargo test
	cd runtime/dataplane/rust && cargo fmt --check \
		&& cargo clippy --all-targets -- -D warnings \
		&& cargo clippy --all-targets --no-default-features -- -D warnings \
		&& cargo clippy --all-targets --no-default-features --features arrow -- -D warnings \
		&& cargo clippy --all-targets --no-default-features --features aot -- -D warnings \
		&& cargo clippy --all-targets --no-default-features --features ffi -- -D warnings \
		&& cargo clippy --all-targets --features serde_json/arbitrary_precision,serde_json/preserve_order -- -D warnings \
		&& cargo test && cargo test --no-default-features \
		&& cargo test --features serde_json/arbitrary_precision,serde_json/preserve_order
	scripts/dataplane-archive.sh >/dev/null
	python3 -m unittest discover -s runtime/dataplane/python -p 'test_*.py' -v
	go test ./runtime/dataplane/go && go test -tags dataplane_cgo ./runtime/dataplane/go
	cd runtime/migrate/go && CGO_ENABLED=0 go build $(GO_BUILD_FLAGS) -o $(CURDIR)/bin/superschematic-migrate ./cmd/superschematic-migrate
	cd runtime/migrate/rust && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& SUPERSCHEMATIC_MIGRATE_BIN=$(CURDIR)/bin/superschematic-migrate cargo test
	cd runtime/versiongraph/rust && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& cargo clippy --all-targets --no-default-features -- -D warnings \
		&& cargo clippy --target wasm32-unknown-unknown -- -D warnings && cargo test \
		&& cargo test --no-default-features && cargo test --features serde_json/preserve_order
	cd runtime/versiongraph/rust-engine && cargo fmt --check && cargo clippy --all-targets -- -D warnings \
		&& cargo clippy --all-targets --all-features -- -D warnings \
		&& cargo clippy --no-default-features -- -D warnings \
		&& cargo clippy --no-default-features --features rusqlite -- -D warnings \
		&& cargo test --features rusqlite && cargo test --features rusqlite,serde_json/preserve_order

# The behaviors' core's Rust workspace (runtime/engine/rust, D103): every
# crate's format; its lints with every feature, with the defaults, with
# none, with each database alone (the adapter's sqlite; the adapter's,
# development mode's and runtime mode's postgres) and with development
# mode's server over no database; and its tests, under the toolchain
# RUSTUP_TOOLCHAIN names. The behaviors read scalars through superscalar's
# core by path, which needs the superscalar checkout
# (scripts/superscalar-dep.sh --checkout). The Rust adapter (rules-adapter)
# runs its store tests and replays the core's transcripts on SQLite, and on
# Postgres as well when SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names one
# (say a container of your own on a spare port,
# postgres://postgres:<password>@localhost:<port>/postgres?sslmode=disable),
# in schemas of its own, as development and runtime mode's tests do; pg's
# connection test reads SUPERSCHEMATIC_ENGINE_TEST_DATABASE_URL. The
# reference host (rules-testkit) replays the recorded scenarios
# (runtime/engine/testdata/scenarios) and the hand-written ones
# (runtime/engine/testdata/rules/scenarios), and holds the transcripts to
# what it writes. Runtime mode's scenarios run the planner and the
# migration runner SUPERSCHEMATIC_BIN and SUPERSCHEMATIC_MIGRATE_BIN name,
# and say so and pass without them. CI's rules-rust-lint job runs the same
# lints and its rules-rust job the same tests against its Postgres, in
# shards (scripts/rules_rust_shards.py). The engine's crates, which this
# workspace held beside these as engine-rust, went with the engine (D103,
# #587).
rules-rust:
	cd runtime/engine/rust && cargo fmt --all --check \
		&& cargo clippy --workspace --all-targets --all-features -- -D warnings \
		&& cargo clippy --workspace --all-targets -- -D warnings \
		&& cargo clippy --workspace --all-targets --no-default-features -- -D warnings \
		&& cargo clippy --workspace --all-targets --features superschematic-rules-adapter/sqlite -- -D warnings \
		&& cargo clippy --workspace --all-targets --features superschematic-rules-adapter/postgres,superschematic-rules-dev/postgres,superschematic-rules-runtime/postgres -- -D warnings \
		&& cargo clippy --workspace --all-targets --features superschematic-rules-dev/server -- -D warnings \
		&& cargo test --workspace --all-features

# Opt-in fast Rust dev/test loop using rustc_codegen_cranelift (cg_clif) via
# scripts/cargo-cranelift.sh across the native crates without catch_unwind
# suites (schema, dataplane, migrate, and the behaviors' core workspace).
# Install the toolchain once with `scripts/cargo-cranelift.sh --install`, or
# override RUST_CRANELIFT_TOOLCHAIN=nightly.
rust-fast-dev:
	cd runtime/schema/rust && $(CURDIR)/scripts/cargo-cranelift.sh test
	cd runtime/dataplane/rust && $(CURDIR)/scripts/cargo-cranelift.sh test
	cd runtime/migrate/rust && $(CURDIR)/scripts/cargo-cranelift.sh test
	cd runtime/engine/rust && $(CURDIR)/scripts/cargo-cranelift.sh test --workspace --all-features --exclude superschematic-rules-wasm --exclude superschematic-rules-handler-wasm

# The behaviors' core's static archive (D103), superschematic-rules-wasm's
# native build, staged where its Go binding links it
# (runtime/rules/go/lib/<goos>_<goarch>).
rules-archive:
	scripts/rules-archive.sh >/dev/null

# Development mode's handler's static archive (D117),
# superschematic-rules-handler-wasm's native build, staged where its Go
# library links it (runtime/rules-handler/go/lib/<goos>_<goarch>).
rules-handler-archive:
	scripts/rules-handler-archive.sh >/dev/null

# The Cranelift data-plane static archive, staged where its Go CGO binding
# links it (runtime/dataplane/go/lib/<goos>_<goarch>).
dataplane-archive:
	scripts/dataplane-archive.sh >/dev/null

# One Go binary that links superscalar's, the version graph's and the
# behaviors' core's archives together and calls each (scripts/link-check.sh,
# runtime/engine/testdata/linkcheck), after checking that each of the three
# defines its own C functions alone. The engine's archive was a fourth until
# the engine went (D103, #587).
link-check:
	scripts/link-check.sh

# The version-graph core's static archive, staged where the Go binding links
# it (runtime/versiongraph/go/lib/<goos>_<goarch>).
versiongraph:
	scripts/versiongraph-archive.sh >/dev/null

# The Go binding embeds this build when cgo is disabled.
versiongraph-wasm:
	scripts/versiongraph-wasm.sh

# Every version-graph scenario (runtime/versiongraph/testdata/scenarios)
# through the Go engine. First on SQLite (D32): the SQLite adapter, with its
# own tests and the SQLite vectors, which need no database server and run
# with or without a Postgres URL. Then through its Postgres adapter,
# against the Postgres that SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL
# names; that pass fails without it.
versiongraph-scenarios: versiongraph
	cd runtime/versiongraph/go && go test -count=1 -v -run 'OnSQLite$$' ./engine/ && go test -count=1 ./sqlite/
	@test -n "$$SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL" || \
		{ echo "set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to the Postgres the scenarios run against (the SQLite pass above needs none)" >&2; exit 1; }
	cd runtime/versiongraph/go && go test -count=1 -v -run '^TestScenarios$$' ./engine/

# Every version-graph scenario through the TypeScript engine. First on SQLite
# (D32): SyncEngine over the SQLite adapter, with the adapter's own tests, the
# SQLite vectors and a kind that gains a column, which need no database
# server and run with or without a Postgres URL (the URL is unset for them,
# so the Postgres tests skip here and run once below). Then on Postgres: the
# Postgres adapter, each operation replayed through SyncEngine, with the
# canonical vectors checked against Postgres, the adapter's, the sweeper's
# and the facade's own tests, and the gained column compared across both
# backends, against the Postgres that
# SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names; that pass fails
# without it.
versiongraph-scenarios-ts:
	cd runtime/versiongraph/typescript && bun install --frozen-lockfile && bun run build && \
		env -u SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL bun test test/scenarios.test.ts test/sqlite.test.ts \
		test/sqlite-vectors.test.ts test/gained-column.test.ts
	@test -n "$$SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL" || \
		{ echo "set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to the Postgres the scenarios run against (the SQLite pass above needs none)" >&2; exit 1; }
	cd runtime/versiongraph/typescript && \
		bun test test/scenarios.test.ts test/canonical.test.ts test/adapter.test.ts test/sweeper.test.ts \
		test/facade.test.ts test/gained-column.test.ts

# Every version-graph scenario through the Rust engine. First on SQLite
# (D32): the SQLite adapter over rusqlite (the rusqlite feature), and its
# fixed layout inside a host's transaction over plain rusqlite (D58), with
# the adapter's own tests, every canonical vector as a round trip and the
# SQLite vectors, which need no database server and run with or without a
# Postgres URL (the URL is unset for them, so the Postgres tests skip here
# and run below). Then on Postgres: the Postgres adapter, the fixed layout
# on Postgres inside a host's transaction over the synchronous postgres
# client, and the crate's other Postgres tests (every canonical vector's
# rendering, the adapter, the sweeper), against the Postgres that
# SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names; that pass fails
# without it. It runs every test target with the feature on, so the SQLite
# tests run again there, and one build serves both passes.
versiongraph-scenarios-rust:
	cd runtime/versiongraph/rust-engine && env -u SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL \
		cargo test --features rusqlite --test scenarios --test sqlite --test host -- --nocapture
	@test -n "$$SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL" || \
		{ echo "set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to the Postgres the scenarios run against (the SQLite pass above needs none)" >&2; exit 1; }
	cd runtime/versiongraph/rust-engine && cargo test --tests --features rusqlite -- --nocapture

# Every version-graph scenario through the Python engine. First on SQLite
# (D32): the SQLite adapter over the standard library's sqlite3, with the
# adapter's own tests and the shared SQLite vectors (testdata/sqlite), which
# need no database server and run with or without
# a Postgres URL (the URL is unset for them, so the Postgres tests skip here
# and run once below). Then on Postgres: the Postgres adapter, with the
# package's other Postgres tests (every canonical vector's rendering, the
# adapter, the sweeper, the facade), against the Postgres that
# SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names; that pass fails
# without it.
versiongraph-scenarios-python:
	cd runtime/versiongraph/python && \
		env -u SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL uv run pytest -v -rs tests/test_scenarios.py tests/test_sqlite.py \
		tests/test_sqlite_vectors.py
	@test -n "$$SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL" || \
		{ echo "set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to the Postgres the scenarios run against (the SQLite pass above needs none)" >&2; exit 1; }
	cd runtime/versiongraph/python && uv run pytest -v -rs tests/test_scenarios.py tests/test_canonical.py \
		tests/test_adapter.py tests/test_sweeper.py tests/test_facade.py

# Starlight site. CI runs this as the docs job (D9); release.yml deploys it.
docs:
	cd docs && bun install --frozen-lockfile && bun run build

# The core with no extension linked (CORE_BIN) builds a DB, an API and a
# General service from the fixture corpus, and loads fixture-behaviors-json,
# fixture-cross-instance-json, fixture-rollups-json, fixture-reactions-json,
# fixture-variants-json, fixture-staterules-json, fixture-numbering-json,
# fixture-approvals-json, fixture-timers-json, fixture-workqueue-json,
# fixture-commerce-json, fixture-derived-json and the TypeScript
# fixture-seats-db, fixture-schedules-db and fixture-pool-db, whose types
# and tables compose the core's behaviors (D10, D104): --emit-ir carries all
# twenty-eight, Seats, Reconcile, Schedules and Pool on their tables, and
# json-schema admits them, but not Links, Search, Queue and Branches, which
# D103 folds into schema features and whose declarations went with the
# engine (D103, #587); fixture-commerce-currency-json holds a
# commerce currency in a Finance.Currency own field (D70). It builds
# fixture-behaviors-json, a General schema.
cli-smoke: $(CORE_BIN)
	@rm -rf /tmp/superschematic-cli-smoke
	@for s in fixture-db fixture-api fixture-general; do \
		$(CORE_BIN) build internal/loader/tsreader/testdata/services/$$s --out /tmp/superschematic-cli-smoke || exit 1; done
	@for s in fixture-db-json fixture-general-yaml fixture-behaviors-json; do \
		$(CORE_BIN) build loader/testdata/services/$$s --out /tmp/superschematic-cli-smoke || exit 1; done
	@$(CORE_BIN) build loader/testdata/services/fixture-behaviors-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-cross-instance-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-rollups-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-reactions-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-variants-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-staterules-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-approvals-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-numbering-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-timers-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-workqueue-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-commerce-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-derived-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build internal/loader/tsreader/testdata/services/fixture-seats-db --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build internal/loader/tsreader/testdata/services/fixture-schedules-db --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build internal/loader/tsreader/testdata/services/fixture-pool-db --emit-ir --out /tmp/superschematic-cli-smoke \
		>>/tmp/superschematic-cli-smoke/behaviors-ir.json
	@$(CORE_BIN) build loader/testdata/services/fixture-commerce-currency-json --emit-ir --out /tmp/superschematic-cli-smoke \
		>/tmp/superschematic-cli-smoke/commerce-currency-ir.json
	@grep -q '"name": "Finance.Currency"' /tmp/superschematic-cli-smoke/commerce-currency-ir.json \
		|| { echo "cli-smoke: the commerce currency fixture's IR names no Finance.Currency"; exit 1; }
	@$(CORE_BIN) json-schema >/tmp/superschematic-cli-smoke/schema-file.json
	@for b in Workflow Comments Revisions Dependencies Rollups Reactions Constants StateRules Approvals Numbering Timers Derived Provenance \
		Lease Assignment Presence Blueprint Budget Retries Stock Calendar Holds Payments Seats Reconcile Schedules Pool; do \
		grep -q "\"name\": \"$$b\"" /tmp/superschematic-cli-smoke/behaviors-ir.json && grep -q "\"const\": \"$$b\"" /tmp/superschematic-cli-smoke/schema-file.json \
			|| { echo "cli-smoke: the core binary does not carry behavior $$b"; exit 1; }; done
	@for b in Links Search Queue Branches; do \
		! grep -q "\"const\": \"$$b\"" /tmp/superschematic-cli-smoke/schema-file.json \
			|| { echo "cli-smoke: json-schema admits $$b, which no registry declares since the engine went"; exit 1; }; done

# examples/migrations: plans its DB service from v1 to v2 for Postgres and
# SQLite with the core alone, gates the plans on their hazards, and applies
# them with superschematic-migrate to a SQLite file, and to a database of
# its own on the Postgres SUPERSCHEMATIC_MIGRATE_TEST_DATABASE_URL names
# when it is set. Needs sqlite3, and psql for Postgres. UPDATE=1 rewrites
# the outputs the docs site quotes (testdata/generated/ there).
example-migrations:
	examples/migrations/scripts/check.sh

# examples/linked-pages: generates the wiki's server and SDK with the core,
# type-checks it with its web page, and runs its test on Bun.
example-linked-pages:
	examples/linked-pages/scripts/check.sh

# examples/support-desk: generates the desk's server, SDK and UI package with
# the core, builds its Vite site, and runs its tests on Bun, on databases of
# their own on the Postgres SUPPORT_DESK_TEST_DATABASE_URL names.
example-support-desk:
	examples/support-desk/scripts/check.sh

# examples/webhook-endpoints: generates the issue tracker's server and SDK with
# the core, and runs it with its workers and another system listening, on a
# SQLite file.
example-webhook-endpoints:
	examples/webhook-endpoints/scripts/check.sh

# examples/workspace-sign-in: generates the server with the core and signs
# people in at a Google the tests play, on a database of their own on the
# Postgres WORKSPACE_SIGN_IN_TEST_DATABASE_URL names.
example-workspace-sign-in:
	examples/workspace-sign-in/scripts/check.sh

# The extraction scrub: the only allowed maintainer mentions are the license
# holder, the GitHub org in module paths and publisher registrations, and the
# maintainer lines; source-tree identifiers, planning ids (wave, review and
# phase numbers) and schema-kind names fail it, and so do the field
# directives D18 moved out of the core IR.
scrub:
	scripts/scrub-check.sh

# Every version site agrees with versions.env, and bump_version.py, which
# writes them, passes its tests. CI runs both in the scrub job.
versions:
	python3 scripts/bump_version.py check
	python3 -m unittest discover -s scripts -p 'test_*.py'

test: go-test catalog-check schema-file-types-check behavior-config-types-check behaviors-check formulas-engine-check ts python rust rules-rust link-check cli-smoke example-migrations versions

lint: go-vet go-fmt-check go-lint map-walk-check scrub

vet: go-vet

fmt:
	gofmt -w $$(git ls-files '*.go')
	cd runtime/http/rust && cargo fmt
	cd runtime/schema/rust && cargo fmt
	cd runtime/dataplane/rust && cargo fmt
	cd runtime/versiongraph/rust && cargo fmt
	cd runtime/versiongraph/rust-engine && cargo fmt
	cd runtime/versiongraph/python && cargo fmt
	cd runtime/engine/rust && cargo fmt --all

clean:
	rm -rf bin
