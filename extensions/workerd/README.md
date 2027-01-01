# extensions/workerd

The self-hosted `workerd` target of the stack model
([docs/stack-model.md](../../docs/stack-model.md), section 22, #1086). It
runs a TypeScript stack's servers, jobs (Cron Triggers and Workflows),
queue and behavior workers, D1 SQLite databases, direct-TCP Postgres
databases, R2 buckets, `MemoryStoreObject` memory stores and one site on
[workerd](https://workerd.dev/), standalone or clustered over a shared
`s3://` or `gs://` bucket, with no Cloudflare account. The guide is
[Self-host on workerd](https://parable-work.github.io/superschematic/guides/stacks/#self-host-on-workerd).

It is a Go module of its own and registers through the public `registry`
package alone (D10); `TestPublicImportsOnly` holds it to that. The
installed `superschematic` binary links it.

| File | What it holds |
| --- | --- |
| `workerd.go` | the platforms, connectors, the target with its values schema, and the closed schemas of the `workerd:` resource types |
| `lower.go` | each platform's `Lower`: `workerd:` nodes, or pulumi-kubernetes nodes when the environment sets `kubernetes` |
| `kubernetes.go` | the Kubernetes lowering, which every deployable of the bundle shares: one Deployment of its image with the secrets its deployables read, the volume a single-mode environment keeps its data on, Services, ServiceAccount and NetworkPolicies |
| `connectors.go` | D1, Postgres (`<FIELD>_URL`, a secret's value), R2, Durable Object, service-binding and site edges |
| `policy.go` | `workerd-cluster-opt-in`, `workerd-no-kv-or-cf-queues`, `public-only-if-exposed`, `workerd-no-untrusted-sandbox`, `workerd-one-site`, `workerd-single-replica` |
| `migrations.go` | the migration runner: Postgres through `superschematic-migrate`, D1 through the bundle's `/__superschematic/admin/d1-migrate` hook |
| `state.go` | the state store, a local directory that `WORKERD_STATE_DIR` overrides |

The bundle itself is written by the core's stack build
(`internal/generator/servergen/workerd.go`, `workerd_capnp.go` for a
multi-isolate one, `workerd_composed_capnp.go` for a composed one that
reaches Postgres, and `workerd_routes.go` for which server takes a request,
in both), and `stack dev` runs it (`cli/stack_workerd_dev.go`).

A bundle's process reads each secret from its own variable,
`WORKERD_SECRET_<NAME>`. A Postgres database's connection string is one,
`WORKERD_SECRET_DATABASE_<SERVICE>_URL` unless the database's setting names
another secret with `urlSecret`.

A call between two servers of the bundle stays in its process, which makes
the key each caller signs with in memory (`stack/workerdconfig/service-keys.js`):
the connector's issuer names a `jwksUrl` that the bundle alone answers, and
the edge has no node. A caller outside the bundle whose key a deploy
creates, such as a server on `tailscale.host`, is refused with a 401.

Environment variables the deploy reads:

| Variable | Used for |
| --- | --- |
| `WORKERD_POSTGRES_URL_<SERVICE>`, else `DATABASE_URL` | migrating a `workerd.postgres` database |
| `WORKERD_MIGRATE_TOKEN` | the Bearer token of the D1 admin hook, which the running bundle's process holds too: a composed bundle's in `WORKERD_SECRET_WORKERD_MIGRATE_TOKEN`, a multi-isolate one's in `WORKERD_MIGRATE_TOKEN` |
| `WORKERD_ADMIN_URL` | the hook's base URL; else `https://<domain>`, else `http://127.0.0.1:<port>` in single mode without `kubernetes` |
| `SUPERSCHEMATIC_MIGRATE` | the path of `superschematic-migrate`, else `PATH` |

## Tests

```sh
go -C extensions/workerd test -short ./...
```

`TestWorkerdClusterTwoNodeFailover` runs two clustered `workerd`
processes; it is skipped under `-short` and when no `workerd` is found.
