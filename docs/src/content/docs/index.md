---
title: superschematic
description: A schema compiler. You write one schema per service; it generates SQL, ORM, REST, types and SDKs.
---

superschematic is a schema compiler. You write one schema per service in
TypeScript, JSON or YAML. The compiler loads it into a Schema IR and runs
the generators that the schema's kind and its `outputs` block select: SQL
DDL, a Go ORM and TypeScript repositories, a REST server (Go chi, Rust
axum or TypeScript Hono), OpenAPI, types in Go, TypeScript, Python and
Rust, and SDKs in those same four languages.

Scalar types (email, UUID, URL, cron, and about fifty more) come from
[superscalar](https://github.com/parable-work/superscalar). An email address
parses the same way in generated Go, TypeScript, Python and Rust.

```
schema source (.schema.ts | .schema.json | .schema.yaml)
  -> superschematic build
     -> sql/         Postgres DDL, and SQLite DDL when a DB asks for it
     -> orm/         Go repositories
     -> api/         Go chi router, middleware, OpenAPI; or a Rust axum crate;
                     or a TypeScript Hono router package
     -> types/       Go, TypeScript, Python, Rust; a Postgres DB's
                     TypeScript package holds its repositories
     -> sdk/         TypeScript, Go, Python, Rust clients
     -> stack/       one environment.json per environment of a Stack service
     -> server/      a Go, Rust or TypeScript entrypoint and Dockerfile per
                     server, job and worker the stack runs
```

Status: pre-release. The first tag is `v0.1.0-alpha.1`. Until it is cut,
nothing is published to npm, PyPI or crates.io, and the Go modules are
consumed at a commit. APIs an extension depends on (`registry`, `loader`,
`cli`, `schemadeps`, `generator.Naming`) are not frozen.

## What the core knows

The core registers eight schema kinds (DB, API, General, Stack, Bucket,
Site, MemoryStore and Tasks), one auth provider (`session`) and the generic
scalar set. A kind, decorator, document,
generator, auth provider or command that only one deployment needs lives in
an extension: a Go package you pass to `cli.New`. The `superschematic`
binary you install (`cmd/superschematic`) is the core with the official
extensions linked: the gcp target, the Cloudflare DNS platform and
target, the kubernetes target, the workerd target, the Tailscale private
network platform, the embedded target, the resolvers of a task's common
inputs, keypair request signing (`keyauth`), OpenID Connect sign-in
(`oidc`), the live data lake (`lake`), and the Pulumi provisioner. The core with none, `internal/cmd/superschematic-core`,
is what the repository's checks build to prove the core works alone.

`examples/acme-schematic` is a complete downstream example. The
[write an extension](/superschematic/extending/write-an-extension/) guide walks
the same surfaces. The official extensions, `extensions/gcp`,
`extensions/cloudflare`, `extensions/kubernetes`, `extensions/workerd`,
`extensions/embedded` and `extensions/pulumi`, are the worked examples of
a deploy target, a DNS platform and a provisioner; see
[stack targets](/superschematic/extending/stack-targets/).
`extensions/keyauth` and `extensions/oidc` are auth providers
([keypair auth](/superschematic/guides/keyauth/),
[OpenID Connect sign-in](/superschematic/guides/oidc/)), and
`extensions/lake` a generator ([live data lake](/superschematic/guides/lake/)).
`extensions/resolvers` is the worked example of a task's input
resolvers; see [Tasks](/superschematic/guides/tasks/#a-go-module-a-rust-crate-a-js-package-an-image).

Names of generated packages come from `superschematic.toml` at the schemas
root. The [naming-file reference](/superschematic/reference/naming/) lists
every key and its default. The [CLI reference](/superschematic/reference/cli/)
lists every command and flag.

A DB table can keep every version of its rows
([versioned tables](/superschematic/reference/versioned-tables/)), and a
tree of such tables can be branched, committed and merged as a whole
([version graphs](/superschematic/reference/version-graphs/)). A database
that already holds data changes through an offline plan between two
versions of its schema
([schema migrations](/superschematic/reference/migrations/)).

A Stack service declares which services run where, in which
environments. `superschematic stack dev` runs an environment on your
machine, `stack deploy` applies one to Google Cloud or Cloudflare, or
to a mix of providers, the kubernetes target renders a cluster's servers,
jobs and workers for you to apply, the workerd target builds a
TypeScript stack for workerd you host, and
`stack build` makes an environment on the embedded target one binary
([stacks and deploys](/superschematic/guides/stacks/)).

A build is one of three modes. The same schemas also run with no
generated code: in [development mode](/superschematic/guides/development-mode/),
whose rows are JSON so that a publish takes effect at once, and in
[runtime mode](/superschematic/guides/runtime-mode/), whose publish
plans and applies the migration while the environment runs.
[A server with no build](/superschematic/guides/engine/) serves a schema of
composed behaviors on development mode.

## Where to start

1. [Prerequisites](/superschematic/start/prerequisites/): the toolchain,
   and setting up a checkout.
2. [Getting started](/superschematic/start/getting-started/): build one
   schema and use its Go and TypeScript types.
3. [How it works](/superschematic/start/how-it-works/): services, kinds,
   outputs, the naming file and the IR.
4. [Your first project](/superschematic/first-project/): grow the acme shop
   into a database, a Go API and a TypeScript API, with SDKs for both.
5. The guides, one per area: [modeling types](/superschematic/guides/modeling-types/),
   [database tables](/superschematic/guides/database-tables/),
   [API routes](/superschematic/guides/api-routes/),
   [auth and permissions](/superschematic/guides/auth-and-permissions/),
   [client SDKs](/superschematic/guides/client-sdks/) in Go, TypeScript,
   Python and Rust, [stacks and deploys](/superschematic/guides/stacks/),
   [a server with no build](/superschematic/guides/engine/), which runs a
   schema with no generated code on development mode, with
   [behaviors](/superschematic/guides/database-tables/#beyond-plain-tables) and
   [work queues](/superschematic/guides/work-queues/), and
   [pages with Topcoat](/superschematic/guides/topcoat/), which call a Rust
   API in-process. [Live subscriptions](/superschematic/guides/subscriptions/),
   [multi-tenancy](/superschematic/guides/multi-tenancy/),
   [collaborative editing](/superschematic/guides/collaborative/),
   [linked, collaborative pages](/superschematic/guides/linked-pages/),
   [tamper-evident audit logs](/superschematic/guides/audit-chain/) and
   [cross-store erasure](/superschematic/guides/cross-store-erasure/) are
   declared on tables and routes too.
   [Events and notifications](/superschematic/guides/notifications/),
   [outside parties](/superschematic/guides/parties/),
   [agent runs](/superschematic/guides/agent-runs/) and
   [runtime providers](/superschematic/guides/runtime-providers/) cover
   the platform features the generated Go, TypeScript and Rust servers
   wire, and the
   [capability map](/superschematic/start/capabilities/) links every guide
   from what you need.

The tutorial's code is `examples/acme-shop`, and the no-build guide's is
`examples/engine-notes`. CI builds and tests both in the release
candidate run on `main` twice a day. [Examples](/superschematic/start/examples/)
lists every example project and the script that runs it.

For what the generated code offers in one language, see the language
pages: [Go](/superschematic/install/go/),
[TypeScript](/superschematic/install/typescript/),
[Python](/superschematic/install/python/) and
[Rust](/superschematic/install/rust/).
