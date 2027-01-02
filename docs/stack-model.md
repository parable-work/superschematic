# Stack model

This is the design of the stack model: how a schema tree declares what
runs where, how superschematic resolves the wiring between the services in
it, and how it deploys them. It is built, except where a section says
what is left (section 14 lists what has not run live). D30 records the
decisions (at commit e8e685a51); this document is
the design they point at. When this document and the code disagree, the
code is right and this document is the defect.

Cite sections by number, as source comments cite `docs/extension-model.md`.
Add a section at the end of its group rather than renumbering.

## 1. Goal

The end state: an engineer has a GCP project and a schema tree of DB and API
services. They enter a project id, a region and, optionally, a domain, and
type in the values of their secrets when asked. superschematic generates and
drives everything else: the cloud resources, the server entrypoints and
images, the database migrations, the deploy order and the CI that runs it.

Principles:

- A fact is declared once. Wiring that follows from the schemas (an API's
  database, the address of a service another one calls) is derived, never
  restated.
- A reference is a value the loader resolves: a service handle (the
  `service({...})` sentinel), a class or a type. Never a name in a string.
- Schemas are static. superschematic reads them and does not run them.
  Everything downstream is a pure function of the schemas and the values an
  environment sets, so it can be checked, diffed and simulated in CI without
  cloud credentials (section 10).
- Mechanisms belong in the core, and platforms and tools in registrations
  (D10). Cloud Run is the first platform and Pulumi the first provisioner;
  neither is special.

Not in scope:

- A general infrastructure language. The resource vocabulary covers what
  deployables need. Anything else is written by hand against generated
  bindings (section 6.6).
- Schema migrations. They belong to `sqlgen` and are designed on their own,
  for Postgres and SQLite. Section 8.4 states what this model needs from
  them.
- Moving the distribution built on the source tree onto this model. Its
  deploy family informed the design; section 16 lists what was kept and what
  was not.

## 2. Three tiers

```
schemas        DB schema (tables)     API schema (operations)     @envVars (settings)
                     |                        |
deployables    database  <--- edge ---    server    --- edge --->   server
                     |                        |
environments   a target (gcp, local, ...) and the values only a person can decide
```

- **Schemas** exist today.
- **Deployables** are the units that run. A database hosts DB schemas and a
  server serves API schemas. Each has needs and provides, and the schemas
  already say most of them (section 3).
- **Environments** place deployables on a target and set the values only a
  person can decide (section 4). A resolver wires every need to something
  that provides it in that environment (section 5).

## 3. Deployables

### 3.1 Kinds

| Kind | Hosts | Provides | Needs |
| --- | --- | --- | --- |
| database | one or more DB schemas | a SQL connection per hosted schema | nothing |
| server | one or more API schemas | an HTTP endpoint per served API | a connection to each served API's database; the address of each service it calls |
| job | one `@job` of an API schema | a run to completion, on a schedule or on demand | its API's needs: the same connection and addresses (D52) |
| worker | one `@worker` of an API schema | a loop that handles a queue's messages until stopped | its API's needs; its queue lives in one of the API's databases (D53) |
| bucket | one Bucket schema | object storage, private, with signed URLs | nothing (D54) |
| memoryStore | one MemoryStore schema | channels, counters, claims and sets that every replica shares and can lose | nothing (D75, section 8.12) |
| site | one Site schema | static files over HTTPS, with a config per environment | the public address of each API it calls (D55) |
| deriver | one `@deriver` of an API schema | a loop that fills the Derived fields of its API's tables, through their repositories (D146), until stopped | its API's needs; its API's database (D74, section 8.8) |
| app | one `@app` of a Rust API schema | the project's own HTTP program over its API's `Deps`, implementations and identity, at an address a server's platform gives it | its API's needs (D78, section 8.6) |

A queue is not a deployable: it lives in the database of the DB schema
that declares it (section 8.8). A second target, and the generic
connector that lets compute mix across targets, come later. Each kind
lands the same way: a deployable kind, a platform per target that
realizes it (section 6.1), and the edges it takes part in.

### 3.2 Defaults

With nothing declared, each API service in a stack is one server, each
`@job` of an API service is one job, each `@worker` of an API service is
one worker, and each DB service is one database. A
deployable is declared only to change that:

- to run several APIs in one process;
- to host several DB schemas on one database.

A declared deployable only groups. It declares no needs: a server's edges
are the union of its APIs' edges, so grouping APIs never restates one.

Each `@deriver` of an API service is one deriver, named `<api>-<deriver>`
as a worker is (D74). An environment's settings element of a deriver
maps the model labels of its tables' Derived configs to provider's
models (`models`) and caps what its answers cost in a UTC day
(`dailyCostCapMicros`), which its platform passes the process as
`DERIVER_MODELS` and `DERIVER_DAILY_COST_CAP_MICROS`; once any
environment maps a label of a deriver, resolution refuses an environment
that runs it and leaves one of its labels unmapped (#651). Each `@app` of an API service is one app too, named
`<api>-<app>` as a job is (D78). An app is never declared in the stack:
the API declares it, and the stack exposes it or turns it off.

### 3.3 Edges

An edge is a need met by something that provides it. There are four
kinds:

| Edge | From | To | Derived from |
| --- | --- | --- | --- |
| sql | server, job or worker | database | the database each served API already names: its `authDb`, or its one DB-kind dependency, as `resolveUpstreamAuth` in `internal/generator/dispatch.go` reads it |
| http | server, job or worker | server | `calls` in the config of each API the calling server serves |
| site | site | server | `calls` in the Site service's config; the server must be exposed (D55, section 8.10) |
| bucket | server or job | bucket | `buckets` in the config of each API the server serves (D54, section 8.9) |
| memoryStore | server, job, worker or deriver | memoryStore | `memoryStores` and `rateLimitStore` in the config of each API the server serves (D75, section 8.12) |

A site edge derives the API's public address and nothing else, since the
browser carries its end user's token. Resolution refuses a site that
calls an API whose server the stack does not expose
(`site-calls-unexposed`), which no browser reaches.

An http edge between deployables on platforms of two providers, which the
generic connector serves (section 6.2, D63), reaches the callee at its
public address too, so its server must be exposed: resolution refuses one
the stack does not expose (`cross-provider-unexposed`).

A job takes its API's edges, from itself (D52): the sql edge to the API's
database, an http edge to the server of each API its API calls, and a
bucket edge to each bucket its API lists. A job
of an API that a declared server serves with the API it calls still
calls over HTTP, with a credential, since it runs in a process of its
own. A worker takes its API's edges the same way (D53); its sql edge is
also how it claims its queue, which lives in that database.

An app takes its API's edges the same way (D78), and is a caller of its
own in a callee's callers field, as a job is. One declared with
`callsApi: true` also takes an http edge to its own API's server (#1394),
through which its parts' `api` calls it. Nothing calls an app over an
edge: people reach it at its address, so an app that people use is
exposed.

`calls` is the one wiring fact between APIs a person writes, because no
schema says that one API's implementation calls another API. It sits in
the API service's config next to `authDb`, because both describe what the
implementation needs, and the implementation belongs to the API (section
8.5). `buckets` sits beside it, for the same reason: the Bucket services
the implementation keeps objects in (section 8.9). So do `memoryStores`
and `rateLimitStore`, the MemoryStore services it shares wake-ups, counts
and claims in (section 8.12):

```ts
// schemas/services/shop-orders/schema.config.ts
import { ShopApi } from "@acme/shop-api";
import { ShopDb } from "@acme/shop-db";
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

export default defineConfig({
  name: "shop-orders",
  kind: SchemaKind.API,
  authDb: ShopDb,
  calls: [ShopApi],
  outputs: { /* ... */ },
});
```

It is written once, as a handle: the callee's imported sentinel, or
`service({ name, kind })` (D34). The config field, the SDK client in the
implementation's `Deps`, the URL, the invoker grant and the network rule
all follow from it. A call between two APIs that one server serves stays an
HTTP call to the server's own address.

`calls` is also a build dependency, since the caller's generated `Deps`
imports the callee's SDK (section 8.5), and `build --with-deps` builds the
callees with the caller. The build plan orders outputs, not whole
services: only a caller's API server reads its callees, so each callee's
SDK builds before the servers that call it, and the caller's other outputs
need nothing of the callee.

- Where the calls form no cycle, each callee builds whole before its
  caller, as `dependencies` and `authDb` order a tree.
- Two APIs that call each other form a cycle between services, which is
  not an error. The tree is then ordered by `dependencies` and `authDb`
  alone. A caller whose callee comes after it builds in two steps: its
  base outputs (the types, SQL, ORM and SDKs) in its place, and its API
  server once its callees' base outputs are built (`buildplan.Steps`).
  `build-all --parallel` names the steps `shop-api (base)` and `shop-api
  (server)`.
- A cycle of `dependencies` and `authDb` still cannot build, and its error
  names each edge (`a depends on b, b authenticates against a`).

`buckets` is no build-order edge. A Bucket service builds nothing, so the
build plan checks each handle's kind, and `build --with-deps` builds the
bucket with its API, but no step waits for it. A server that serves two
APIs listing one bucket has one bucket edge to it, as it has one http edge
to an API both call.

`memoryStores` is a build-order edge, unlike `buckets`: a MemoryStore
service builds its definitions, which the API's server imports, so the
store builds before each API that lists it. A server's memory stores are
the union of its APIs', one edge each.

Building is not deploying: two servers that call each other still have no
callee-first rollout (section 5.3), and resolution refuses them
(`call-cycle`, section 6.10) unless one server serves both APIs.

The build cache still stores a service as one entry, written after its
last step. A caller's key adds each callee's key, taken without the
callee's own calls, so two APIs that call each other hash without a cycle.
What a caller reads of a callee is its SDK and its types, which that key
covers.

### 3.4 Bindings in the generated config

Each edge adds a typed field to the server's generated config. The env
loaders `envgen` writes for Go, Rust and TypeScript, and the
`values-schema.json` beside them, gain:

- a database field per sql edge. It holds a connection the edge's connector
  fills (a Cloud SQL connector configuration on GCP, a connection string
  locally), not a string the application parses;
- a service field per http edge. It holds the callee's base URL, the
  source of the service credential and the headers that carry it (section
  9.2);
- a bucket field per bucket edge. It holds the bucket's name and, for a
  bucket an emulator serves, the emulator's endpoint, with no credential
  (D54, section 8.9);
- a memory store field per memoryStore edge. It holds the store's name,
  its URL, the server's CA when it has one, the authentication and, in a
  member of a parameterized environment, the member's name, with no
  credential (D75, section 8.12);
- a callers field per served API with a service clause, `<API>_CALLERS`
  (`SHOP_API_CALLERS`), named by the core's rule alone over the API's own
  name. It holds what the server's `ServiceAuthenticator` checks: the
  issuers it accepts, with their keys and audience, and the deployable
  each caller identity is, which the connectors of the http edges to the
  API write together, and of the callers from outside the stack that the
  server's settings name (section 9.2);
- an identity config field per served API whose server authenticates with
  the identity runtime (D50: its `authDb` declares the user model),
  `<API>_IDENTITY` (`SHOP_API_IDENTITY`), named as the callers field is.
  It holds the identity runtime's config as one JSON string: the
  session's lifetime, the cookie, the trusted origins and the password
  hash's cost. The environment sets it with its `env` settings, a literal
  or a parameter; without one the server's platform gives its identity
  config (`PlatformSpec.IdentityConfig`), as the `local` platform's turns
  the session cookie's `Secure` off over plain HTTP; without either it is
  unbound, and the server runs with the runtime's defaults. Its binding
  names the API in `identityOf`. A job has none (section 8.7). The
  config's `rateLimits` raises the session routes' rate limits or turns
  them off, for a test suite (#1039): resolution refuses a literal that
  does for a server on a platform that does not say an environment may
  (`PlatformSpec.RelaxedIdentityRateLimits`), which the `local` server
  and app platforms alone do;
- a CORS field per served API that a site calls, `<API>_CORS`
  (`SHOP_API_CORS`), named by the core's rule over the API's own name as
  the callers field is. It lists the public origin of each site whose site
  edge reaches the API, which its server answers CORS for (D55, section
  8.10). For any other origin the field answers no preflight, which goes
  on to the API, whose identity runtime answers the trusted origins of its
  identity config (D55, amended).

A site has no config of its own to fill: its one binding per site edge,
named after the API it reaches, is what the deploy writes into the site's
config for the environment, which the browser reads when the site loads.

An API's database field comes from its `authDb`, or its one DB-kind
dependency, as its sql edge does (section 3.3).

The Go loader has the first three. The API package's `EnvConfig` embeds
the `@envVars` type and adds a field per edge, a `stackconfig.Database`, a
`stackconfig.Service`, a `stackconfig.Bucket` or a `stackconfig.MemoryStore`
from the Go HTTP runtime. The generated `LoadEnvConfig` reads each field.
For a database, the generated loader or entrypoint passes the field name
and `os.Getenv` to `stackconfig.LoadDatabaseFrom`. For client versions it
passes the value of `MIN_CLIENT_VERSIONS` to `clientversion.Parse`.
Custom Go runtimes must expose these functions and `clientversion.Setting`
before the corresponding packages are regenerated. The bundled Go runtime
keeps `stackconfig.LoadDatabase` and `clientversion.Load` for older callers.

`values-schema.json` lists each derived field in
`x-superschematic.envVars` with `derived` (the edge kind), `service` and
`variables`, and each of its variables as an optional string property
that the platform sets, not a deployment's values. The callers field is
in neither Go's `EnvConfig` nor `values-schema.json`, since its variables
follow the environment's edges: the generated entrypoint reads it with
`stackconfig.LoadCallers` (section 8.1). The TypeScript API package's
`EnvConfig` holds all four, read through the TypeScript HTTP runtime's
readers (section 8.6). The Rust API crate's `EnvConfig` holds them too,
beside the API's CORS field and, for an API over the user model, its
identity config, read through the Rust HTTP runtime's `stackconfig`
readers (D57).

What a connector derives for each edge kind has a contract, in
`ir/derived_value.go` and `ir/service_auth.go`. Resolution checks every
connector's value against it and refuses one that breaks it with a
`lowering` failure that names the member at fault:

| Edge | Value | Members |
| --- | --- | --- |
| sql | `ir.DatabaseConnection` | `url`, a connection string; or `cloudSql`, a Cloud SQL connector configuration: `instance` (the instance connection name), `database` and `user` (the IAM database user); or, on Workers, `d1`, a D1 database bound to the Worker (D64): `binding`, the name of its `d1` binding, and `database`, the database's uuid |
| http | `ir.ServiceEndpoint` | `url`, the callee's base URL; on Workers, an optional `binding`, the service binding the caller reaches the callee's Worker through (D64): `name`, the binding's name, and `worker`, the callee's Worker; and an optional `credential`: its `source` (`google-id-token`, `token-file` or `signed-token`, the runtimes' sources of section 9.6), the settings that source reads (`audience`, `tokenFile`, `issuer`, `key`), and the `headers` that carry it, which include `Service-Authorization`. A signed token's `key` is an Ed25519 private JWK's JSON or the PEM of its PKCS#8 encoding, and a secret member (below) |
| bucket | `ir.BucketConnection` | `name`, the bucket's name with its provider; an optional `endpoint`, the base URL of an emulator that serves the provider's API in its place; and, on Workers, `binding`, the name of the Worker's `r2_bucket` binding, with `r2`, the credential that signs URLs for the bucket's objects (D64): `account`, `accessKeyId` and `token`, a secret member (below). `r2` needs `binding`, and `binding` excludes `endpoint`. On gcp it holds no credential: the workload's own account reaches the bucket (D54) |
| http, for the callee's `<API>_CALLERS` | `ir.ServiceAuth` | `issuers`, each an `ir.ServiceAuthIssuer`: `issuer` and `issuerAliases`, `audience`, `algorithms`, `jwksUrl` or `keys` (each a `jwk`, a public JWK's JSON, or a `pem`, an Ed25519 public key's SubjectPublicKeyInfo PEM, D63), `subjectClaim`, `maxLifetimeSeconds`, and `callers`, each a `subject`, the `deployable` it is and the APIs it `serves`. A connector gives one issuer per edge, listing the edge's caller (`Connected.Callee`), and resolution merges the edges to the API by issuer (section 9.2) |
| site | `ir.SiteEndpoint` | `url`, the API's public base URL, its server's `PublicAddressOf` (section 6.1) |
| memoryStore | `ir.MemoryStoreConnection` | `store`, the MemoryStore service's name; `url`, `redis://` or `rediss://`; `ca`, the PEM of the server's CA, with `rediss://` only; `auth`, `iam`, which needs `rediss://`, or `none`; and `member`, the member's name in a member of a parameterized environment (D75) |
| site, for the callee's `<API>_CORS` | `ir.CORSPolicy` | `origins`, the public origin of each site whose site edge reaches the API, in the order of the edges, each once: `<scheme>://<host>[:<port>]` or a reference. Resolution writes it from the sites' public addresses (D55) |

A member holds a string or a reference to an output or a parameter. A
credential's `source` and `headers` are literals, as are an issuer's
aliases, algorithms, subject claim and maximum lifetime, a whole number,
and a caller's deployable and the APIs it serves. A member the contract
lacks, or that the credential's source does not read, is refused.

The members a Worker alone reads, a database's `d1`, a service's `binding`
and a bucket's `binding` and `r2`, are read by the TypeScript runtime's
readers, for its Workers entry (section 18.5). The Go and Rust readers
refuse each of their variables, saying only a Worker reads it, and the
parity vectors hold that refusal as a vector's `workerOnly`.

In environment variables, a derived field is one variable per member:
the field's name, an underscore and the member's path in upper snake case,
with a list of strings joined by commas (`SHOP_DB_DATABASE_URL`,
`SHOP_DB_DATABASE_CLOUD_SQL_INSTANCE`, `SHOP_API_SERVICE_URL`,
`SHOP_API_SERVICE_CREDENTIAL_HEADERS`, `SHOP_MEDIA_BUCKET_NAME`,
`SHOP_DB_DATABASE_D1_BINDING`, `SHOP_MEDIA_BUCKET_R2_ACCESS_KEY_ID`). A list of
strings one of which is a reference, such as the origins of a CORS field
whose site's address is an output, is one concatenation of them and the
commas (`SHOP_API_CORS_ORIGINS`, D55). A list of objects, or an empty
list, is a variable that holds the list's length, and each object's
members follow the list's name and the object's index
(`SHOP_API_CALLERS_ISSUERS=1`, `SHOP_API_CALLERS_ISSUERS_0_AUDIENCE`). A
whole number is its decimal. `ir.DerivedVariables` encodes a value that
way for platforms, and the generated loaders read it back.
Each variable is a plain string a platform can set from an output
reference, or from its secret store for a member such as a signing key.

A secret member is one the contract marks as holding a secret: a
signed-token credential's `key`, and an R2 credential's `token` (D64)
(`ir.SecretDerivedMember`). A
connector derives it as a reference to an output, never a literal, so
`environment.json` never holds it, and resolution refuses a literal one
(`lowering`). `ir.DerivedVariables` marks its variable `Secret`, and a
platform sets that variable from its secret store, never as a plain value
(D63): gcp writes a Secret Manager secret of the deployable's own,
`<stack>-<environment>-<deployable>-<variable>`, a version whose data is
the reference, and the deployable's accessor grant, and mounts the
variable with `valueSource.secretKeyRef` at that version, so a new key
rolls out a new revision. The local target's process already reads the
key it references from the environment's state directory, which its
provisioner resolves when it starts the process (section 8.3). The Pulumi
program exports no output a secret member references.

Not taken: the value as one JSON document in one variable. Every
provisioner would have to render references inside a JSON string, and no
member of it could come from a secret store.

Field and variable names follow a naming-file rule over the callee's
service name, with the core's rule as the default (D7, D8). The
`[derived_fields]` table holds a template per edge kind, `database`,
`service`, `bucket` and `memory_store`, in which `{SERVICE}` is the DB,
called API, Bucket or MemoryStore service's name in upper snake case.
They default to `{SERVICE}_DATABASE`, `{SERVICE}_SERVICE`,
`{SERVICE}_BUCKET` and `{SERVICE}_MEMORY_STORE`. envgen
and the resolver (`stack.Input.FieldNames`) name the fields by the same
templates.

A server's own `@envVars` type holds only the application's settings. The
loader refuses an `@envVars` field whose name collides with a derived one:
the derived field's name, or that name followed by an underscore. The
second form covers each of its variables, and any member a later contract
adds. The resolver applies the same rule (`field-collision`).

The generated entrypoint (section 8.1) reads these fields, so application
code never names an environment variable. It replaces a hand-written
`main` that connects with `os.Getenv("DATABASE_URL")`, as
`examples/acme-shop` did before its stack.

## 4. Authoring

### 4.1 The Stack kind

A stack is a service of the core kind `Stack`, whose decorators come from
`@superschematic/stack`. The stack takes its service's name. Its schema
files declare the stack, any deployables that differ from the defaults, and
the environments, a class each. A sketch over acme-shop:

```ts
// schemas/services/shop-stack/schema.config.ts
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

export default defineConfig({
  name: "shop-stack",
  kind: SchemaKind.Stack,
  outputs: {},
});
```

```ts
// schemas/services/shop-stack/src/stack.schema.ts
import { ShopApi } from "@acme/shop-api";
import { ShopDb } from "@acme/shop-db";
import { ShopOrders } from "@acme/shop-orders";
import { environment, server, stack } from "@superschematic/stack";

@stack({ deploy: [ShopApi, ShopOrders], expose: [ShopApi] })
export abstract class Shop {}

@server({ serves: [ShopApi, ShopOrders] })
export abstract class Backend {}

@environment({ target: "local" })
export abstract class Dev {}

@environment({
  target: "gcp",
  gcp: { project: "acme-staging", region: "us-east1" },
  domain: "staging.acme.dev",
  dns: { cloudflare: { zone: "acme.dev", zoneId: "023e105f4ecef8ad9ca31a8372d0c353" } },
})
export abstract class Staging {}

@environment({
  target: "gcp",
  gcp: { project: "acme-prod", region: "us-east1" },
  domain: "acme.dev",
  settings: [
    { of: ShopDb, tier: "db-custom-2-7680", highAvailability: true },
    { of: Backend, minInstances: 1, env: { LOG_LEVEL: "warn" } },
    { of: ShopOrders, job: "ShipOrders", schedule: "*/5 * * * *" },
  ],
})
export abstract class Production {}

@environment({
  parameters: ["pr"],
  settings: [{ of: Backend, env: { PREVIEW_ID: { parameter: "pr" } } }],
})
export abstract class Preview extends Staging {}
```

- **`@stack`** declares the stack, once per schema. **`deploy`** names
  the entry points, API, DB and Site services. Everything they reach
  through `authDb`, DB dependencies and `calls` joins the stack, so
  `shop-db` needs no mention, and a site brings the APIs it calls.
- **`expose`** names what is reachable from outside the environment, an
  API's handle or an `@server` class. Everything else is internal, and
  reachable only along its edges. A site is always exposed, named here or
  not, and every API a site calls must be (D55, section 8.10), unless the
  site serves it on its own origin.
- **`origins`** put a site and APIs it calls on one origin in every
  environment (D91, section 8.10): `{ site: ShopWeb, apis: [ShopApi] }`
  serves shop-api under `/api/shop-api` on shop-web's address, as `stack
  dev`'s proxy serves it, and `apis` left out serves every API the site
  calls.
- **`images`** list what the stack adds to the image of a deployable
  that runs code (D144, section 8.2): `{ of: ShopApi, packages:
  ["chromium"] }`, or `{ of: ShopOrders, worker: "PrintInvoices", extend:
  "docker/invoices/Dockerfile" }`. `of` names the deployable as a settings
  element does, each once. The stack holds them, not an environment,
  since one image serves every environment.
- **`@server`** declares a deployable only to change a default. Here it
  runs both APIs in one process in place of their two default servers. Its
  edges are its APIs' edges: shop-db through `authDb`, and shop-api
  through shop-orders' `calls` (section 3.3). **`@database`** (`hosts`)
  puts several DB schemas on one database in the same way.
- **`target`** picks a target (section 6.3). The target's values sit under
  its name, `gcp` here, and are checked against the schema the target
  registers. An environment that inherits its target names it again to
  change one of them.
- **`domain`** is where exposed servers are reached, and **`dns`** places
  its records on a DNS platform (section 6.9), named as its one key.
  Production omits `dns` and gets the target's default, Cloud DNS.
- **`settings`** sets values per deployable. `of` is a service handle or
  an `@server` or `@database` class. `platform` places the deployable on
  another platform than the target's, and every key but `of`, `job`,
  `worker`, `platform`, `env`, `schedule`, `timeZone`, `enabled`,
  `onDeploy`, `instances` and `concurrency` is a platform
  setting, which the loader checks against that platform's settings
  schema. `env` binds the server's `@envVars` fields, each to a literal
  or to `{ parameter }`, a parameter of the environment that the deploy
  run supplies. tsc checks the same in the editor (section 4.3).
- **A job's settings** name the job beside its API's handle: `{ of:
  ShopOrders, job: "ShipOrders", schedule: "0 * * * *", timeZone:
  "America/New_York", enabled: false }` (D52). `schedule` and `timeZone`
  replace the `@job` decorator's, and `enabled` turns the schedule on or
  off; every other key is the job platform's setting, and `env` binds the
  job's fields, its API's, over what the API's server is given. Settings
  merge over the `extends` chain as a server's do. A schedule runs unless
  the settings turn it off, except in a parameterized environment, whose
  members run none unless their settings turn it on (section 8.7).
  `onDeploy: true` runs the job once on every deploy, after the rollout
  and before the contract phase (D52, amended); unlike a schedule, a
  member inherits it, and `onDeploy: false` turns it off.
- **A worker's settings** name the worker beside its API's handle: `{ of:
  ShopOrders, worker: "FulfilOrders", instances: 3, concurrency: 8,
  enabled: false }` (D53). `instances` is how many run, one unless set,
  `concurrency` replaces the `@worker` decorator's, and `enabled: false`
  runs none; every other key is the worker platform's setting, and `env`
  binds the worker's fields, its API's, over what the API's server is
  given (section 8.8).
- **`Preview extends Staging`** inherits Staging's values, and `parameters`
  makes it a family of environments, one per value (section 5.4). An
  `@environment` class extends only another `@environment` class.

Every class of the schema carries one of the four decorators and holds no
fields. The kind's verification checks that, and that each class a
declaration names is an `@server` or `@database` class of the schema, so
the data forms are held to it too. Each decorator writes a declaration on
its class's `TypeDef` (`Stack`, `Server`, `Database` or `Environment`),
and `ir.StackOf` assembles them into the `ir.Stack` the resolver reads,
its deployables in name order and its environments in the order they are
declared, which the generated CI deploys them in (section 11.3). The
TypeScript reader numbers each `@environment` class
(`EnvironmentDecl.Order`): schema files in path order, and the classes of
a file in source order. A data form writes `order` itself, and an
environment without one comes after those with one, by name (D47); the
kind's verification refuses two environments with one order. The
TypeScript writer writes the environment classes last, in their order,
and leaves the property out.

Every declaration has the JSON and YAML data forms every schema has. A
class is a type, and its declaration the key the decorator writes. A
handle is written `{name, kind}`, and a settings `of` or an `expose` entry
`{service: {name, kind}}` or `{deployable: Backend}`, and a job's `of`
`{service: {name, kind}, job: ShipOrders}`. The target's values are
`values`, a job's `schedule`, `timeZone` and `enabled` keys of their own,
the DNS platform `{platform, values}`, an env value `{value}` or
`{parameter}`, and the parent the type's `extends`:

```yaml
types:
  Production:
    name: Production
    role: EmbeddedStruct
    environment:
      order: 3
      target: gcp
      values: { project: acme-prod, region: us-east1 }
      domain: acme.dev
      settings:
        - of: { service: { name: shop-db, kind: DB } }
          values: { tier: db-custom-2-7680, highAvailability: true }
        - of: { deployable: Backend }
          values: { minInstances: 1 }
          env: { LOG_LEVEL: { value: warn } }
        - of: { service: { name: shop-orders, kind: API }, job: ShipOrders }
          schedule: "*/5 * * * *"
```

A stack is named by no other service, so it has no sentinel, and its
schema files import its siblings' sentinels, which `build` writes first.
Its one generator, `stack` (`internal/generator/stackgen`), loads each
service the stack reaches, resolves every environment (section 6.10) and
writes each to `<output-root>/stack/<stack>/<environment>/environment.json`.
A resolve check fails the build and names the stack, the environment and
each problem with its code. The output is keyed by the service's name, so
build-all cleans, stores and restores it from the config alone.

`internal/generator/stackgen/testdata` holds the stack `stack/stacktest`
builds by hand, on its fake target, written in TypeScript and in YAML over
services shaped like acme-shop's. Its `environment.json` goldens are
stacktest's.

### 4.2 Secrets

A `Secret<T>` field of a server's `@envVars` is a secret in every
environment. A secret is identified by the type that declares the field
and the field's name, not by the server that reads it. The IR already
records where an inherited field was declared (`FieldDef.InheritedFrom`,
`ir/types.go:312`).

So a value declared once is stored once:

```ts
export abstract class PaymentsSecrets {
  STRIPE_KEY: Secret<string>;
}

@envVars export abstract class ShopApiConfig extends PaymentsSecrets {
  LOG_LEVEL: Default<LogLevel, "info">;
}

@envVars export abstract class OrdersConfig extends PaymentsSecrets {}
```

- In each environment, `PaymentsSecrets.STRIPE_KEY` is one secret. Every
  server whose config includes the field gets an accessor grant to it:
  here, the servers of shop-api and shop-orders.
- Two servers whose config is the same type share all its secrets with no
  further declaration.
- The base may carry `@envVars` too. A service's config is the `@envVars`
  class no other `@envVars` class extends, which holds every field it
  inherits; two that do not extend one another fail the load (D94).
- The platform stores the secret (Secret Manager on GCP, a gitignored file
  locally) under a name derived from the declaring type and the field.

A value is entered with `superschematic stack secrets set <environment>`.
It asks, with the terminal's echo off, for every secret of the
environment that has no value and every platform credential that has
none (section 7.3), or for the one secret named
(`PaymentsSecrets.STRIPE_KEY`), which it asks for even when it has a value,
to replace it. With no terminal, `--from-stdin` or `--value-file` gives the
value of the one secret named, less one trailing newline; no argument takes
one, which the shell's history and the process list would show. Each value
goes through the target's secret store, keyed
by the secret's identity, to Secret Manager on GCP, and never into a log.
For a local environment it goes to the `secrets.env` that `stack dev`
reads (section 8.3), the one file a value is written to. A parameterized
environment's members share its secrets, so `secrets set` takes no
parameter values.

On a cloud target the secret itself, without a value, is a node of the
environment's graph, so on a fresh environment `stack deploy` creates it
in its infrastructure step. The deploy then needs a value for every secret before its next step:
at a terminal it asks for each one missing, and elsewhere, as in CI, it
stops and names them, and `secrets set` gives them. `secrets set` on a
secret whose storage does not exist yet says to deploy first. Resolution
checks that every secret field has a binding; `stack plan`, a cloud
preview (section 10), lists the secrets with no value.

Credentials a platform generates are not secrets in this sense, and nobody
enters them: a database password where IAM authentication is unavailable,
or an edge's key pair (section 6.2).

Not taken:

- Secret classes declared in the stack and bound to each server's field,
  which is a second declaration plus a binding per server.
- One secret per field name across servers, which makes a string the
  identity: `API_TOKEN` means different things to different servers.
- One secret per server and field, which enters and rotates a shared value
  once per server.

### 4.3 Typed authoring

tsc checks what the loader checks, so a mistake shows in the editor where
it is typed. The loader stays the source of truth and runs every check
again; the types are the early warning. Nothing here changes how
superschematic reads a schema, because the walker evaluates decorator
arguments as data either way. The TypeScript form's load reports tsc's
diagnostics too, so a settings value tsc refuses also fails `build` at the
line that holds it.

- **Handles carry their kind and config type.** `ServiceHandle<K, C>` in
  `@superschematic/schema-config` has two phantom type parameters, the
  kind as a string and the config type, with defaults, so a bare
  `ServiceHandle` is any handle. An API's generated `service.generated.ts`
  writes both: `service<"API", ShopApiConfig>({ name: "shop-api", kind:
  SchemaKind.API })`, with `ShopApiConfig` imported as a type. The second
  names the API's config, the `@envVars` class no other extends (D94),
  so the sentinel is written after the service loads; the sentinel
  sweep, which reads only configs, keeps the type a build wrote. A DB or
  General handle has no config type, nor has an API without a TypeScript
  `@envVars` class, and `service()` infers the
  kind from its argument (`kind: SchemaKind.DB` gives `ServiceHandle<"DB">`).
  No person writes either parameter. `calls` takes `ServiceHandle<"API">`,
  so tsc refuses a DB handle there, and `buckets` takes
  `ServiceHandle<"Bucket">`, which a Bucket service's sentinel gives
  (D54), and `memoryStores` and `rateLimitStore` take
  `ServiceHandle<"MemoryStore">` (D75). A third parameter, `J`, names an API's
  jobs, its `@job` classes (D52): `service<"API", OrdersConfig,
  "ShipOrders">`, with `unknown` for the config type of an API without
  one. It defaults to `string`, any job, and the sweep keeps it as it
  keeps the config type. A fourth, `W`, names its workers, its `@worker`
  classes (D53): `service<"API", OrdersConfig, "ShipOrders",
  "FulfilOrders">`, with `never` for the jobs of an API that declares
  none. It defaults to `string` too.
- **Targets type their own values and settings.** `@superschematic/stack`
  declares an empty `Targets` interface. Each target's authoring package
  augments it with the target's environment values and a settings type per
  deployable kind, the way D16 types each behavior's config:

  ```ts
  declare module "@superschematic/stack" {
    interface Targets {
      gcp: { values: GcpValues; server: CloudRunSettings; database: CloudSqlSettings; job: CloudRunJobSettings; worker: WorkerPoolSettings; runner: WorkerPoolSettings };
    }
  }
  ```

  `target` takes a key of `Targets`, so a target no installed package
  augments is refused, and the values under the target's name take its
  `values` type.
- **`@environment` infers each settings element.** Its signature has two
  `const` type parameters: the target, inferred from `target` alone, and
  the `settings` tuple. Each element is checked by its `of`:
  - an API handle takes the target's `server` settings, and an `env`
    typed from the handle's config type;
  - an API handle beside a `job`, which must be one of the handle's jobs,
    takes the target's `job` settings, a `schedule`, a `timeZone` and
    `enabled`, and an `env` typed from the handle's config type (D52);
  - an API handle beside a `worker`, which must be one of the handle's
    workers, takes the target's `worker` settings, `instances`,
    `concurrency` and `enabled`, and an `env` typed from the handle's
    config type (D53);
  - a DB handle takes the target's `database` settings and no `env`;
  - a DB handle beside `runner: true`, which named an engine's runner
    (D58), is refused: a DB service has no engine types (D103), and a
    table's deadlines and changes are its API's `@behaviorWorker`'s,
    which an element names as it names a worker;
  - a Bucket handle takes the target's `bucket` settings and no `env`
    (D54);
  - a MemoryStore handle takes the target's `memoryStore` settings,
    `enabled` and no `env` (D75);
  - an `@server` or `@database` class takes either kind's settings and an
    `env` of any field, since tsc cannot see what a declared deployable
    serves;
  - an element that names a `platform`, which may be another target's,
    takes any settings key, and so does every element of an environment
    that names no target. Such an environment sets no target values.

  A key an element does not take is refused, as `env` keys are. The keys
  of `env` are the config's fields, `Secret<T>` fields left out so a
  literal for one fails, and each takes its field's type unwrapped, or
  `{ parameter }`. `Default<T, V>`, `Validate<T, C>` and the other wrappers
  in `packages/schema/src/wrappers.ts` share a phantom base,
  `Wrapped<T>`, through which a mapped type takes T back, and `Nullable`
  is dropped. A string enum field also takes its values as strings
  (`LOG_LEVEL: "warn"`).

`@ts-expect-error` fixtures pin the behavior:
`packages/schema-config/src/service-handle.typecheck.ts` for handles, and
`packages/stack/test/environment.typecheck.ts`, which augments `Targets`
with a target of its own, for the rest. `make ts` runs tsc over both.

Not taken:

- Checks in the loader only, which leaves every mistake to `superschematic
  build`.
- Settings as class fields with type-level literals, such as
  `shopApi: Settings<typeof ShopApi, {...}>`, after `Relation<Product,
  {...}>`. The walker would have to resolve `typeof` on a handle, and a
  field type cannot see the decorator's `target`, so platform settings
  would stay unchecked.

## 5. Resolution

### 5.1 Inputs and output

The resolver reads the Stack schema, the IR of every service it references,
and one environment. It writes the resolved environment to
`<output-root>/stack/<stack>/<environment>/environment.json`:

- the deployables, each with its platform and settings;
- the edges, each with its connector;
- a binding for every config field of every server, from one of four
  sources:

| Source | Example | Decided by |
| --- | --- | --- |
| literal | `LOG_LEVEL = "warn"` | the environment |
| secret | `STRIPE_KEY` | the platform stores it; a person enters the value |
| derived | the shop-db connection | the edge's connector, asked once |
| parameter | `pr` | the deploy run |

- the resource graph the platforms and connectors lower it to (section 6.4).

The resolved environment is the only input that renderers and provisioners
read. None of them recomputes an address or a name.

### 5.2 Checks

Resolution fails on:

- a required config field with no binding and no default;
- an `env` key that is not a field of the server's `@envVars`, or a literal
  for a `Secret<T>` field;
- a handle whose kind does not match the service it names;
- a deployable its platform cannot realize, such as a Go server on a
  platform that runs only TypeScript;
- an edge that no connector realizes between the two platforms;
- an exposed deployable that is not a server;
- a target's policy rule over the resource graph, such as "production
  databases are highly available" or "nothing is public unless exposed".

### 5.3 Deploy order

The order comes from the graph:

1. infrastructure;
2. the migrations' `expand` steps, which the running servers survive;
3. servers, jobs and workers, callees before callers, so a new caller
   never meets an old callee (a job or a worker calls what its API calls,
   and nothing calls either);
4. the jobs that run on every deploy, once each, now that every server of
   the new version runs (D52, amended): a jobs step that holds no
   resources;
5. the migrations' `contract` steps, once no server of the previous
   version runs (D27);
6. exposure.

The provisioner applies in that order (section 6.5).

An app rolls out in step 3, in the wave after each server of its API as
well as after its callees (D78).

### 5.4 Parameterized environments

An environment with `parameters` is a family. Each member extends its
parent: it shares the parent's infrastructure (a Cloud SQL instance, a
VPC) and creates its own deployables, named with the parameter's value.
Each platform says how it parameterizes a deployable: a Cloud Run service
suffixed `-pr123`, or a database `shop_db_pr123` on the parent's instance.
A parameter value is never written into a generated file. The provisioner
supplies it at run time.

An IAM grant has no name to suffix, so a member that adopts its parent's
account shares the grants the parent makes to it: the parent owns them, and
the member's destroy leaves them. A platform or a connector names such nodes
in `MayInherit`, and resolution marks one `inherited` in the member when the
parent's graph has a node of its ID, type and properties and it reads nothing
of the member's own, a parameter or an output of a node the member makes. Any
other is the member's to make.

## 6. Plug-in interfaces

Six registrations keep platforms and tools independent of each other and
of the core:

- a deployable is placed on a **platform**;
- an edge between two placed deployables is realized by a **connector**;
- a **target** names a platform for each deployable kind;
- a **DNS platform** holds an environment's domain records (section 6.9);
- a **provisioner** turns the resulting resource graph into running
  resources;
- a **CI renderer** writes a stack's workflow for one CI system from its
  resolved environments (section 11.3).

### 6.1 Platform

A platform realizes one deployable kind on one runtime: Cloud Run servers,
Cloud SQL databases, local processes, a local Postgres container. It
registers a `PlatformSpec`:

- `Provider`, the provider it runs its deployables on: `local`, `gcp`,
  `cloudflare`, `fake` (D63). Two platforms of one provider meet only
  through a connector that names both; between two of different providers
  that no connector names, the generic connector serves an http or a site
  edge (section 6.2);
- `Kind`, the deployable kind, and what it accepts: `Languages` for a
  server, job or worker platform, spelt as `outputs.api.language` spells
  them (`GO`, `TYPESCRIPT`, `RUST`), since a job or a worker is written in
  its API's language, or `Dialects` for a database platform (`postgres`,
  `sqlite`), in order of preference;
- `Settings`, the JSON Schema of its settings (`minInstances`, `tier`);
- `IdentityConfig`, for a server platform, the identity config (a JSON
  object) a server on it runs each API over the user model with unless its
  environment sets the API's identity config field (section 3.4, D50); the
  `local` platform's turns the session cookie's `Secure` off;
- `RelaxedIdentityRateLimits`, for a server or an app platform that runs
  on the engineer's own machine: an environment may raise the session
  routes' rate limits or turn them off through the identity config's
  `rateLimits` (#1039). Resolution refuses such a config on a platform
  that leaves it unset;
- `NoIdentity`, for a server platform that runs no identity runtime, why
  not: resolution refuses a server of an API over the user model on it as
  unrealizable, giving the reason. With `IdentityDatabases` beside it, the
  database platforms it does run one over, it refuses only a server whose
  API's `authDb` the environment places elsewhere. `cloudflare.workers`
  sets both, naming `cloudflare.hyperdrive` (section 18.6, D64, D92);
- `NameOf` and `AddressOf`, how it names and addresses a deployable in an
  environment. Under a parameter the name references the parameter
  (`{"$concat": ["shop-api-", {"$parameter": "pr"}]}`), and an address
  usually references an output of one of the deployable's nodes;
- `ServiceAudience`, for a server platform, the audience a service
  credential for the server carries, which a caller from outside the stack
  carries too unless its declaration names another (section 9.2, #1409);
- `ExternalCredential`, for a platform that runs code, the service
  credential a deployable on it sends an API outside the stack, for the
  audience the environment's `uses` entry names (section 9.2). Without
  one, resolution refuses the audience;
- `PublicAddressOf`, where a browser reaches an exposed deployable from
  outside the environment, beside `AddressOf`, where an edge inside it
  does (D55). Resolution asks it for each exposed deployable and records
  it in `environment.json` as `publicAddress`. A site edge derives the
  API's from its server's, and a site's own is the origin the CORS field
  of each API it calls lists, so a site platform must have one. The local
  target's is the loopback URL, as its address is. On gcp it is
  `https://<host>`, the server's host under the environment's domain, or
  its `run.app` URL without a domain, where its ingress lets a browser
  reach it; a site's is `https://<site>.<domain>`, or without a domain
  `http://` and its load balancer's address. The generic connector, which
  joins deployables of two providers, reaches a callee there too (D63);
- `Lower`, a pure function from the environment and the resolved
  deployable, bindings included, to the deployable's resources and, for an
  exposed server, the DNS records it needs (section 6.9). A deployable it
  cannot realize, such as one whose name its provider refuses, it refuses
  with `registry.Unrealizable`, which resolution reports as unrealizable
  rather than as a failed lowering (D64).

A resource a platform leaves without a phase gets the default of its
producer: rollout for a server's, a job's or a site's own resources,
infrastructure for a database's. A job platform's `AddressOf` may return
nothing, since no edge reaches a job, and its `Lower` reads the job's run
from the deployable's `Job` (D52). A worker platform's does the same,
reading the worker's run from the deployable's `Worker`: its queue, its
instances and its concurrency (D53). A site platform needs no languages or
dialects; its `Lower` reads what the site builds and serves from the
deployable's `Site`, and writes `ir.SiteDigestToken` where the digest of
the files it serves goes, which the deploy pins (D55).

### 6.2 Connector

A connector realizes one edge kind between two platforms: Cloud Run to
Cloud SQL over sql, Cloud Run to Cloud Run over http. It registers a
`ConnectorSpec` with the edge kind, its `From` and `To` platforms and a
pure `Connect`, which returns the resources the edge needs (an IAM grant, a
Cloud SQL connection on the service) and the value of the derived binding.
One connector serves an edge kind between two platforms; a second is
refused. An http edge between two APIs one server serves runs from the
server to itself, and its connector derives the server's own address.
`From` is a server, a job or a worker platform: a job takes its API's
edges, and so does a worker, so a target that places jobs or workers
registers a connector from its job or worker platform for each edge its
servers take, which may share the server connector's `Connect`.

A generic connector covers a pair of platforms on different providers that
no specific connector serves, such as a Cloudflare Worker calling a Cloud
Run server. It reaches the callee at its exposed address, and it
authenticates with a key pair generated for the edge:

- the private key goes into the caller's secret store;
- the public key goes into the callee's config;
- the caller signs a short-lived token with the key, and the callee's
  `ServiceAuthenticator` (section 9.2) verifies it.

This works between any two platforms and needs no long-lived cloud
credential, such as a service account key, on the other provider.

It is built (D63), ahead of the second target, in `internal/stack/generic`.
The core registers it beside the local target, as two `ConnectorSpec`s
with `Generic` set and no platform named: `generic.http` and
`generic.site`. `Registry.Connector` returns the connector that names
both platforms when one does, and otherwise the generic one of the edge's
kind when both platforms are registered and their `Provider`s differ, so
a specific connector always wins. Two platforms of one provider that no
connector names still have none (`no-connector`), and a sql or a bucket
edge across providers needs a connector that knows both, such as
Hyperdrive to another cloud's Postgres (section 6.8).

- **A site edge** derives the API's public address, as every site
  connector does (`ir.SiteEndpoint`, D55), with no resource.
- **An http edge** needs the callee exposed (`cross-provider-unexposed`,
  section 3.3) with a public address its platform gives (`lowering`
  without one). It adds the edge's two key slots, a and b (section 9.2),
  which two edges from one caller to two APIs of one callee share. Each
  slot is a key node, `<caller>.calls.<callee>.key.<slot>`, a
  `tls:index/privateKey:PrivateKey` of the Pulumi `tls` provider with the
  algorithm `ED25519`, and a rotation node,
  `<caller>.calls.<callee>.key.<slot>.rotation`, a
  `time:index/rotating:Rotating` of the Pulumi `time` provider, whose
  `rotationRfc3339` replaces the key node (`ir.Resource.ReplacedBy`). The
  caller's value is the callee's public address and a `signed-token`
  credential, `issuer` the caller's deployable and `audience` the
  callee's, whose `slots` hold each slot's `key`, a reference to its key
  node's `privateKeyPemPkcs8` and a secret member (section 3.4), and
  `rotates`, its rotation node's `rotationRfc3339`. The callee's issuer is
  the caller, with both key nodes' `publicKeyPem` as its keys (`pem`),
  EdDSA and tokens of at most 300 seconds.

The provider generates the key, keeps it in the provisioner's state and
writes it as PEM, the private key PKCS#8 and the public key
SubjectPublicKeyInfo (RFC 8410), not as JWKs. So the HTTP runtimes read
both PEMs beside a JWK, and compute the key's `kid`, its RFC 7638
thumbprint, from the key itself (section 9.2). The root module pins the
type's schema at pulumi-tls 5.6.2 (`internal/stack/generic/schemas`,
`internal/tools/providerschemas`), and the connector registers it
(`ConnectorSpec.ResourceTypes`), so a key node validates in an
environment of any target; a distribution passes the version to the
provisioner (`stack.GenericKeyProviderVersion`). The rotation node's
type is pinned the same way at pulumi-time 0.1.1, which pulumiverse
releases (`internal/stack/generic/timeschemas`, whose pin names the
repository), and a distribution passes its version and its plugin's
download URL, `github://api.github.com/pulumiverse`
(`stack.GenericRotationProviderVersion`,
`stack.GenericRotationPluginDownloadURL`), which the Pulumi program writes
as each rotation node's `version` and `pluginDownloadURL`.

The local target's connector names its two process platforms, so the
generic one never serves a local edge, and its own key pairs, whose
`privateJwk` and `rotates` the provisioner resolves from the state
directory, stay the local ones. They have the same two slots per edge,
which the provisioner rotates itself (section 9.2).

#### A deploy across providers (D63, issue #643)

An environment that mixes providers deploys as one program under its
target's state, not as one stack per platform. The generic connector's key
node is one node whose outputs reach both sides of an edge: the caller's
secret version and the callee's callers field (above). In one program
those are output references the provisioner orders; in a stack per
platform, each would be a cross-stack reference that exports a private
key as a stack output, which D63 refused ("the Pulumi program exports no
output a secret member references"). The deploy order is already one
graph's waves, callees first, across every deployable; per-platform
stacks would interleave updates of several stacks within a wave, with no
one state to record a failed step in. So the environment's target keeps
what a run has one of: the provisioner, the state, the deploy lock and
the manifest. What is a provider's own follows the provider.

- **Guests.** Resolution records each provider other than the target's
  own that a settings platform places a deployable on as a guest
  (`ir.GuestProvider`, `environment.json`'s `guests`): the provider, its
  deployables, and the registered target whose provider it is
  (`registry.Registry.ProviderTarget`; a target's provider is the one its
  default platforms share, `TargetProvider`). A provider no target has,
  such as a private network's hosts, leans on the environment's target.
- **Credentials.** A platform names the secrets its provider reads when it
  is a guest (`PlatformSpec.Credentials`); a target's own platforms sign in
  as the target's CI identity and name none. Resolution checks them as a
  DNS platform's are, and refuses a variable two secrets would set.
  `CredentialsOf` returns them after the DNS platform's and the networks',
  so bootstrap creates and asks for each in the environment's target's
  secret store, and plan, deploy, destroy and outputs hand each to the one
  program. A call of a guest target's seam carries its provider's
  credentials in `registry.Run.Env`, since the deploying process signs in
  to the environment's target, and the seam reads a variable there before
  the process's environment: each cloudflare seam that is handed a run
  (its migration and queue runner, job runner, builder, bundle and site
  stores, state store and `PreDestroy`) reads `CLOUDFLARE_API_TOKEN` and
  a Hyperdrive origin's variable so. Bootstrap and the secret store are
  handed no run; the core calls only the environment's target's
  bootstrap. gcp's seams sign in through application default
  credentials, which no variable of a run carries, and its platforms name
  no credentials.
- **Builds and pins.** A guest's deployable is built, published and fetched
  through its guest target's seams: its image through that target's
  builder, its bundle through that target's bundle store. Pins are the
  environment's, as before.
- **Sites.** A guest's site builds as any site does, and its files and its
  config go up through its guest target's site publisher: a deploy
  publishes them before the site's wave, `stack build` uploads them, and a
  deploy that places sites' files beside the program fetches them from
  there. A site's target, not the environment's, says whether its files
  are placed.
- **Queues.** `stack queue` on a guest's database runs its document
  through the guest target's queue runner, so a D1 database's dead
  messages are read through the cloudflare target beside a Cloud SQL
  one's through gcp's.
- **Secrets.** A `Secret<T>` field's value goes to the store of each target
  its readers are on: `stack secrets set`, the deploy's prompt and its
  check that every secret has a value all reach each store. A credential's
  value stays in the environment's target's store.
- **Migrations.** A database migrates through the runner of the target
  that serves it, readied once per target (`MigrationPreparer`), so a D1
  database migrates through the cloudflare target's runner beside a Cloud
  SQL one through gcp's. A job runs through its target's job runner.
- **Destroy.** `stack destroy` has the environment's target's
  `PreDestroy` ready the run, then each guest target's, once per target
  in the order `guests` names them, with that provider's credentials in
  the run, before the one program is destroyed; the first failure stops
  the destroy. A parameterized member's R2 buckets on a cloudflare guest
  are emptied so, as they are when cloudflare is the target.
- **Policy rules.** Each rule sees its own provider's part of the
  environment: the target's rules leave a guest's deployables and the
  nodes they own alone, and each guest target's rules run over its guest's
  part alone. A node two providers' deployables own, such as an edge's
  key, is in both parts. A rule that judges the whole environment, such as
  the embedded target's one-binary rule, which refuses a deployable placed
  on another provider, sets `PolicyRule.Whole`.

`stack/stacktest`'s `GuestExtension` is a second fake provider with a
target of its own, and `GuestShop` is MixedShop's shape on the fake target:
shop-storefront and shop-pricing on the guest's bundle platform, and
shop-pricing's SQLite database on its database platform.
`GuestSiteShop` adds shop-web on the guest's site platform.
`internal/stackdeploy`'s `TestDeployDrivesEachProvidersSeams` deploys
GuestShop through both targets' fakes, `TestDeployPublishesAGuestsSite`
publishes GuestSiteShop's site through the guest's, and
`TestRunQueueReachesAGuestsDatabase` runs `stack queue` on pricing-db,
and `TestDestroyReadiesEachGuest` has the guest target's `PreDestroy`
ready Staging after the fake target's.

Not built yet, each refused or left as it was:

- a guest's values: an environment enters only its target's values, so a
  guest platform that needs its own, such as Workers' `accountId`, cannot
  take them yet, and the cloudflare platforms name no credentials;
- a guest's bootstrap, which a guest target whose seams need cloud storage
  first, as the cloudflare target's bundle store does, would run beside
  the environment's target's;
- a guest's CI identity in the generated workflow, which signs in to the
  environment's target alone.

### 6.3 Target

A target is a named bundle, registered as a `TargetSpec`, of:

- a platform for each deployable kind. A kind it names none for is
  refused in its environments: a stack whose APIs declare jobs resolves
  only on a target with a job platform, or with each job placed on one by
  a settings `platform`, and one whose APIs declare workers likewise needs
  a worker platform;
- optionally, a database platform per SQL dialect
  (`DatabasePlatforms`): a database whose DB services all list that
  dialect first goes on it, unless a settings `platform` places it. The
  local target keeps a sqlite-first database in a SQLite file this way
  (section 18.13, D64);
- the schema of its environment values (`project` and `region` for
  `gcp`);
- its default DNS platform (section 6.9);
- the provisioner that applies its environments, whose state backend its
  bootstrap creates (section 6.5);
- the schema of the properties of each resource type its platforms,
  connectors and DNS platform emit (section 6.4);
- policy rules over the resource graph, each a named check over the
  resolved environment.

`gcp` is Cloud Run, Cloud SQL, Secret Manager, Cloud Build with Artifact
Registry, and a load balancer. `local` is processes, one Postgres container
per environment and a gitignored secrets file (section 8.3). The core
registers `local`, so every binary has it. Its resource types are the
core's own `local` provider's (a container, a database, an edge's key
pair, a process and a job), not a Pulumi package's, since its own
provisioner is the only one that applies them.

Every deployable records its own placement in the IR from the start; the
environment's target is only the default. A `settings` entry can place one
deployable on another target's platform, for example a TypeScript server on
Cloudflare Workers in an otherwise gcp environment. An edge a specific
connector serves resolves through it; an http or a site edge between
platforms of two providers that none serves resolves through the generic
connector (section 6.2, D63); any other edge is a resolve error that names
the pair: "no connector from fake.run to fake.edge over http". The
provisioner already runs several providers in one program, so mixing
changed connectors and the runtimes' key formats, not the provisioner.
The deploy seams of a guest provider's deployables are its own target's
(section 6.2, D63, issue #643).

### 6.4 Resource graph

The resource graph is the contract between platforms and connectors on one
side and provisioners on the other. A node has an id, a resource type,
properties and dependencies. A property may reference another node's output
or a parameter.

In `environment.json` a reference is an object with one reserved key:
`{"$output": {"resource": "shop-api.service", "name": "uri"}}`,
`{"$parameter": "pr"}`, or `{"$concat": [...]}` for strings and references
joined. A node also records its phase (infrastructure, rollout or
exposure), whether it is `inherited` from the parent environment
(section 5.4), and its `owners`: the deployables, edges or DNS that
produced it. An output's name may be a path into the output, names joined
by dots with list indexes in brackets: the gcp target reads a certificate
authorization's record as `dnsResourceRecords[0].data`. Two producers that return the same node share it, and two that
return different nodes under one id fail. A node's `dependsOn` holds the
dependencies its producer named and every node its properties reference.
A node is `byProperties` when its provider knows the resource by its type
and properties alone: an IAM grant that adds one member to one role is the
same grant whichever node makes it, and deleting it under either deletes it.
A producer gives equal ones one id, so their owners share the node. The gke
target names the grants to an account made elsewhere by the account's email,
the role's part and the resource, not by the workload.

Resource types and properties use Pulumi package schemas as their
vocabulary (`gcp:cloudrunv2/service:Service`,
`kubernetes:apps/v1:Deployment`):

- they are published, machine-readable and versioned, and cover GCP,
  Kubernetes, Cloudflare and the other clouds;
- Kubernetes types map one to one onto apiVersion and kind, and the
  providers bridged from Terraform map one to one onto Terraform resource
  types. A provisioner other than Pulumi therefore translates names, not
  structures.

A target pins each provider schema's version and checks in the schemas of
the types it uses. A Go tool with a `-check` mode keeps them current, as
`internal/tools/scalarcatalog` does for the scalar catalog, so properties
validate offline. The gcp target pins pulumi-gcp in
`extensions/gcp/schemas/pulumi-gcp.json`: the release, the digest of each
upstream file the schemas come from, and the types its platforms,
connectors and DNS platform emit. `extensions/gcp/internal/tools/providerschemas`
writes one file per type beside it, and CI runs it with `-check`. The
target registers each file as the JSON Schema of its type's properties,
with every object type closed, since Pulumi refuses an unknown property.
The root module pins one type the same way, the generic connector's key
node, `tls:index/privateKey:PrivateKey` at pulumi-tls 5.6.2, in
`internal/stack/generic/schemas`, which the connector registers itself
(D63). pulumi-tls is bridged through the Terraform plugin framework, whose
`bridge-metadata.json` has no alias table, so the tool takes a type's
Terraform name from the metadata's renames table there.

Each pinned file also records the type's Terraform name and any property
renames, taken from the bridged provider's published mapping:

```json
{
  "token": "gcp:cloudrunv2/service:Service",
  "terraform": {
    "type": "google_cloud_run_v2_service",
    "renames": {
      "invokerIamDisabled": "invoker_iam_disabled",
      "template.containers.envs": "env"
    }
  },
  "inputProperties": { "...": "..." },
  "requiredInputs": ["location", "template"],
  "types": { "gcp:cloudrunv2/ServiceTemplate:ServiceTemplate": { "...": "..." } }
}
```

- `inputProperties` and `requiredInputs` are the type's own, and `types`
  holds every object and enum type they reach. Descriptions are left out.
- A rename's key is the property's path: the Pulumi names from the
  resource down, joined with dots, through lists and objects alike.
- The mapping is `bridge-metadata.json`, which the bridge publishes beside
  `schema.json`. Its alias table names the Terraform type each token is
  the current name of, and every list and block field. A property's
  Terraform name is its snake case, except a list the bridge pluralized
  (`env` is `envs`), which a list field names. The tool fails on a list no
  field names rather than guess. Pulumi's full mapping (`pulumi package
  get-mapping terraform gcp`) agreed with every path of the first pin, but
  it needs the provider's plugin, so the tool does not read it.

The Pulumi provisioner uses the token as it is. A Terraform-family
provisioner such as OpenTofu uses `terraform.type` and `renames`, so adding
one is a lookup, not a translation layer. A round-trip test, from Pulumi
names to Terraform and back over every pinned type, lands with that
provisioner. Kubernetes types need no mapping, because a token is an
apiVersion and a kind: pulumi-kubernetes is native, not bridged, so its
pin (`"native": true`) fetches `schema.json` alone and its files record
no `terraform` (section 21). A Pulumi `oneOf` becomes JSON Schema's
`anyOf`, since a union's alternatives may overlap, as a Kubernetes
string and an enum of strings do.

Not taken:

- Terraform provider schemas as the vocabulary. They are the most widely
  shared: OpenTofu speaks them, and Pulumi and Crossplane both generate
  providers from them. But the first provisioner would run them through
  Pulumi's bridge for arbitrary Terraform providers, a less mature path
  than its native GCP provider, and Kubernetes fits them poorly.
- A vocabulary of superschematic's own, which re-models every cloud
  resource it uses and needs a mapping per resource per provisioner.

### 6.5 Provisioner

A provisioner takes a resource graph to running resources and back:

- `Render(environment, dir)` writes the tool's program for the
  environment's resource graph where a person can read it;
- `Plan`, `Apply` and `Destroy` run with credentials, against a state
  backend the target's bootstrap created;
- `Outputs` reads the applied graph's outputs. They feed the bindings
  (section 6.6) and the deploy manifest (section 11.2).

A provisioner registers a `ProvisionerSpec` that holds an implementation of
the `Provisioner` interface: `Render(environment, dir)`, then `Plan`,
`Apply`, `Destroy` and `Outputs`. Each run takes a request that carries the
resolved environment, the parameter values of the run, the rendered
program's directory and the state backend: its URL and its secrets
provider. `Apply` applies one step of the deploy order, so the deploy runs
image builds and migrations between steps. `Render` takes the whole
environment, not only its graph, because the program exports every output
the environment references, a deployable's address included.

Pulumi is the first provisioner:

- **Driven from Go.** superschematic drives Pulumi through the Automation
  API, so it can put image builds, migration jobs and readiness checks
  between steps in deploy order, and run previews in CI.
- **Rendered as Pulumi YAML.** The program is one resource per graph node,
  with its properties, `dependsOn` and `${node.output}` references. It needs
  no compile step and diffs cleanly in review. `pulumi convert` turns it
  into Go or TypeScript for anyone who ejects.
- **State in the project.** State lives in a GCS bucket with a Cloud KMS
  secrets provider, both created by bootstrap, so no Pulumi Cloud account is
  needed.

`extensions/pulumi` builds it. The program, `Pulumi.yaml`:

- belongs to a project named after the stack (`shop`). Each run of an
  environment is a stack of it: `staging`, or `preview.pr-123` for a member
  of a parameterized environment;
- declares each parameter as a string of the project's config, which the
  run sets, so one program serves every member and no value reaches the
  file;
- keys each node by its ID, with every character other than a letter, a
  digit, `_` and `-` turned into `-`, and names it by the ID, so state is
  keyed on the ID. An output reads `${shop-api-service.uri}`, and may be a
  property path (`dnsResourceRecords[0].data`). Literal strings escape `$`;
- gives a node the `version` option for the plugin version the
  distribution pins for its package (`gcp`), which is the version of the
  provider schema the target checks properties against (section 6.4);
- reads an inherited node through a stack reference to the parent
  environment's stack;
- exports every node's `id` and every output the environment references,
  each as `<node>.<output>`.

The driver opens a local workspace over the rendered directory, with the
request's backend and secrets provider: `gs://` and `gcpkms://` for the gcp
target, `file://` and a passphrase in tests. It refuses a directory whose
program is not the one the environment renders, and it fails with a clear
error when the `pulumi` CLI is not on PATH.

- `Plan` previews the whole program and maps each step to a change: create,
  update, replace or delete.
- `Apply` runs `up` with the step's nodes as targets. A targeted update
  deletes any resource the program dropped that depends on a target, so
  those resources are targets too. The last step that holds nodes runs `up`
  over the whole program, which deletes whatever else the graph dropped.
- A member first checks that the parent's stack exports every output it
  reads. A stack reference would read a missing one as null.
- A node can become inherited after a member was deployed with it as its own.
  Before an `up` or a destroy, a member whose state holds a resource of such
  a node's name and type, and of the ID the parent's stack exports for it,
  takes it out of its state and leaves the resource: the parent holds it.
  References to it in the member's state go with it. One of another ID is the
  member's own, and is deleted, as is one the parent's stack does not hold
  when the member is destroyed. `Plan` writes no state and lists no change for
  a node the deploy takes out.
- A provider knows some resources by their properties alone, and their nodes
  say so (`ir.Resource.ByProperties`, section 6.4). Before an `up`, the
  provisioner compares each resource of the state with those nodes, by type
  and by the properties it was last given, with parameters and outputs
  resolved. One that is a node under another ID becomes that node in the
  state, and any other equal one leaves it, so the `up` neither makes nor
  deletes the resource. That includes one whose own node is now another
  resource, such as a grant of a workload that moved to another account, since
  replacing it would delete the first. One that is no node's is deleted. A
  member gives up one whose ID its parent's stack exports, under any node.
- `Destroy` deletes the resources and removes the stack.
- `Outputs` leaves out secret outputs, and the unknowns of a step not yet
  applied.

The CLI keeps each stack's settings file beside the program. A fresh
checkout has none, so the driver writes the request's secrets provider into
it. Its integration test runs every operation against a `file://` backend
with the `random` provider, which needs no credentials. CI installs the CLI
at `PULUMI_VERSION` in `tools.env`, the version of the Go SDK the module
requires.

Later provisioners are registrations: OpenTofu over the same graph, or
Kubernetes manifests that a GitOps controller applies, for Kubernetes
targets.

### 6.6 Bindings

After apply, the provisioner's outputs become a generated, typed binding
for code outside the stack. It is a Go package, with TypeScript later, that
has one value per environment and one field per deployable
(`shopstack.Staging.ShopAPI.Address`,
`shopstack.Staging.ShopAPI.Account.Email`). Hand-written Pulumi programs
read it over Pulumi stack references; scripts and CI read it over the
outputs file.

The outputs file, `outputs.json`, is the core's: `stack outputs
<environment> --out <file>` writes one run's (section 11.1), and stdout
without `--out` gets the same bytes. It is a versioned JSON object:

```json
{
  "version": 1,
  "stack": "shop-stack",
  "environment": "Preview",
  "parameters": { "pr": "123" },
  "resources": {
    "shop-api.service": { "url": "https://shop-api-pr-123-3kq7x2-ue.a.run.app" }
  }
}
```

`version` is the format's version, 1 today, and a reader refuses any
other; `stack` and `environment` name the environment the run applied;
`parameters`, present only for a member of a parameterized environment,
are the run's values; and `resources` holds what the provisioner's
`Outputs` read, by node ID and output name, without the secret ones. The
type is `stack.RunOutputs`, with `stack.UnmarshalOutputs` to read one and
`stack.NewOutputs` to make one; `stack.Outputs` returns it from Go.

`extensions/pulumi/bindings` is the generator. It reads each environment's
`environment.json` and the outputs file beside it; its `Outputs`,
`NewOutputs`, `UnmarshalOutputs`, `OutputsVersion` and `OutputsFile`
forward to the core's. A build writes
`<output-root>/stack/<stack>/<environment>/environment.json`, and `stack
outputs <environment> --out` with that directory and `outputs.json` puts
the run's file beside it. It writes two packages:

- **The values** (`shopstack`). `Environment` has a field per deployable,
  and a value per applied environment (`Staging`). A deployable's field
  holds its name and address in the environment, and a field per node it
  owns with that node's outputs. A node an edge owns sits with the edge's
  server; DNS records sit in a field of their own. An output is a string, a
  bool, a float64 or `any`, typed by the values the outputs files hold. A
  parameterized environment has no value: each member is a run of its own.
- **The stack references** (`shopstackpulumi`). The same types over Pulumi
  outputs, and a function per environment that reads one over a stack
  reference to its stack. A member's function takes the parameter values:
  `shopstackpulumi.Preview(ctx, "123")`.

Generate the binding again after an apply. Its goldens and a compile test
that builds a program against both packages are in the generator's
`testdata`.

The binding is the escape hatch. A resource the vocabulary lacks is written
by hand, in a program of its own, and references the stack's resources
through the binding rather than through a copied name. An environment can
name such a program, and the provisioner applies it after the stack. That
last part is not built: the Stack IR has no field for the program yet.

### 6.7 Registry surface

There are six specs, registered like the others in section 3 of
`docs/extension-model.md`. The core registers one target, `local`, with
its platforms, connectors and provisioner (section 8.3, and D30, amended:
the core registers the local target), and one CI renderer, `github`
(D47); every other is an extension's.

- `RegisterPlatform(PlatformSpec)` refuses a malformed or repeated name, a
  missing or malformed provider (D63), an
  unknown deployable kind, a server platform without languages or a
  database platform without dialects (or either with the other's list), an
  unknown or repeated language or dialect, a settings schema that does not
  compile, an identity config that is not a server platform's JSON object,
  and a missing `NameOf`, `AddressOf` or `Lower`.
- `RegisterConnector(ConnectorSpec)` refuses a malformed or repeated name,
  an unknown edge kind, a missing platform or `Connect`, a second
  connector for one edge kind between the same two platforms, and a
  resource type schema that does not compile or that another registration
  holds differently (`ResourceTypes`, for a type no target registers). A
  generic connector (D63) names no platform, serves an http or a site
  edge, and is the only one of its edge kind.
- `RegisterTarget(TargetSpec)` refuses a malformed or repeated name, an
  unknown deployable kind, a database platform named for an unknown
  dialect or empty, a values or resource type schema that does not
  compile, a resource type another target or a DNS platform registered
  with a different schema, and a policy rule without a name or a check, or
  with a repeated name, and a deploy seam it cannot use (section 11.1):
  any but `Secrets` without a provisioner, and `Bootstrap`, `Migrations`,
  `Builder` or `CI` without `State`.
- `RegisterDNSPlatform(DNSPlatformSpec)` refuses a malformed or repeated
  name, the reserved name `manual`, a values or resource type schema that
  does not compile, a resource type a target or another DNS platform
  registered with a different schema, and a missing `Lower`. Its
  `ResourceTypes` are the schemas of the types its `Lower` emits, for a DNS
  platform of another provider than the target's, and its `Credentials`
  name the secrets its provider reads when the provisioner runs (section
  6.9).
- `RegisterProvisioner(ProvisionerSpec)` refuses a malformed or repeated
  name, a missing implementation, and a tool without a name or a version,
  or listed twice. Its `Tools` are the command-line tools it runs, which
  a generated CI job installs (section 11.3).
- `RegisterCIRenderer(CIRendererSpec)` refuses a malformed or repeated
  name, a renderer with neither a `Render` nor a `RenderTasks`, and an
  install directory that is not a relative path inside the repository.
  `Render` writes a stack's workflow; `RenderTasks` writes a Tasks
  service's (`docs/extension-model.md`, section 3.18).

A name is lowercase words joined by dots or hyphens (`gcp.cloudrun`).
`Finalize` checks that each connector but a generic one joins registered
platforms of the kinds its edge joins. It checks that each platform a target names is
registered and of the kind it places, that each database platform it
names for a dialect runs that dialect, and that a DNS platform or
provisioner the target names is registered; a target may name neither.

The acceptance test is D10's. `stack/stacktest` imports only the public
`registry`, `stack` and `ir` packages, registers a fake target with its
platforms, connectors, DNS platform and provisioner, and resolves a stack
over the acme-shop services. Its golden `environment.json` files are under
`stack/stacktest/testdata/golden`.

### 6.8 Targets after Cloud Run

| Target | Platforms | Connectors | What is specific to it |
| --- | --- | --- | --- |
| GKE | Kubernetes servers; Cloud SQL databases | GKE to Cloud SQL through Workload Identity and the Cloud SQL proxy; server to server through a Service and a NetworkPolicy derived from the edge | only the Cloud SQL connector; the Kubernetes server platform is shared |
| Hosted Kubernetes (EKS, AKS, DOKS and others) | Kubernetes servers; the cloud's managed Postgres, or an in-cluster operator | a database connector per cloud; the shared Kubernetes connector between servers | the database platform and its connector |
| Cloudflare | Workers for TypeScript servers (the generated TypeScript server uses Hono, which runs on Workers); D1 for SQLite-dialect databases | Hyperdrive to a Postgres database on another target; service bindings between Workers | everything, but through the same specs; designed as a standalone target in section 18 (D64) |

Resolution refuses a Go or Rust server on Workers, by the languages the
platform declares (section 5.2).

The shared Kubernetes server platform and its connector between servers
are built as the `kubernetes` target (section 21, #634), with its job,
worker and deriver platforms; the GKE and hosted Kubernetes rows'
database platforms and connectors are not.

### 6.9 DNS

An environment with a `domain` places the domain's records on a DNS
platform. DNS is a platform kind of its own rather than part of a target,
because a domain's DNS often lives with a different provider than its
compute.

Exposure produces records in a neutral shape (name, type, value): the host
of each exposed server and of each site, which is always exposed (D55),
and the records its certificate needs for validation. The DNS platform
lowers them to its provider's resources, in the same provisioner run as
the rest of the environment.

A DNS platform registers a `DNSPlatformSpec`: the JSON Schema of an
environment's values for it (a zone) and a pure `Lower` from the records
to resources. It is a spec of its own, not a `PlatformSpec`, because it
lowers records rather than a deployable. The spec also holds:

- `ResourceTypes`, the schemas of the resource types `Lower` emits, which a
  DNS platform of another provider than the target's brings itself. They
  register as a target's do (section 6.4), under the same rule: one schema
  per type, whoever registers it.
- `Credentials`, the secrets the platform's provider reads when the
  provisioner runs, such as an API token. Each names a secret in the
  target's secret store, the environment variable the provider reads it
  from, and what the engineer enters. Resolution writes them into
  `environment.json` under `dns.credentials`, even before any server is
  exposed. The target's bootstrap asks for each and stores it, and a plan,
  apply or destroy reads it and sets the variable for that run of the
  provisioner. No value reaches the resource graph, the rendered program
  or a file.

v1 has two DNS platforms:

- **Cloud DNS**, the gcp target's default. It writes into the managed zone
  in the environment's project that holds the domain.
- **Cloudflare DNS**, `cloudflare` in `extensions/cloudflare`. Its values
  are `zone`, the name of the zone that holds the domain; `zoneId`, the
  zone's identifier; and `proxied`, false by default. It refuses a domain
  or a record outside the zone, and a record type other than A, AAAA,
  CNAME and TXT. Each record is a `cloudflare:index/dnsRecord:DnsRecord`
  of pulumi-cloudflare 6.25.0, whose schema the extension pins, named by
  its full name:
  - records are DNS-only by default, with a TTL of 300 seconds;
  - `proxied: true` proxies each host's A, AAAA and CNAME records, with
    Cloudflare's automatic TTL. It never proxies a TXT record, or a name
    whose first label begins with an underscore, such as a certificate's
    `_acme-challenge` record, which must answer with its own value;
  - TXT content is written as quoted character strings of at most 255
    bytes, as Cloudflare stores it, and a trailing dot is dropped from a
    name and from a literal CNAME target.

  Its one credential is an API token with the DNS Edit permission on the
  zone, which the provider reads from `CLOUDFLARE_API_TOKEN`. Its secret
  is `<stack>-cloudflare-dns-<zone>`, the zone's dots as underscores
  (`shop-cloudflare-dns-acme_dev`). A zone's name holds no underscore, so
  two zones never share a secret, and a stack's environments in one zone
  share the token.

  The zone id is a value rather than looked up by the zone's name. The
  lookup is a function call (`cloudflare:index/getZone:getZone`), which
  the resource graph and the Pulumi YAML renderer cannot express, and it
  would make every plan depend on Cloudflare's API. The id is on the
  zone's Overview page and is not a secret.

An environment whose domain has no DNS platform the provisioner can write
gets `manual`, and `stack plan` prints the records to create.

Being a platform kind makes DNS the first mix of providers in v1, before
compute can mix (section 6.3). DNS records are not edges, so this needs no
connector.

### 6.10 How resolution drives the specs

`stack.Resolve` (`internal/stack`) is a pure function of the registry, a
stack, the facts of the services it references and one environment. The
facts come through a plain struct, `stack.Service`: name, kind, `authDb`,
`dependencies`, `calls`, the API language, the SQL dialects and the
`@envVars` fields with their `Secret`, `Default` and `InheritedFrom`. It
works in stages and stops at the end of the first stage that fails, so
every model check reports before anything is connected or lowered:

1. It merges the environment's `extends` chain: values and settings merge
   key by key, the parent first, and parameters add up.
2. It collects the services the stack reaches, makes the default
   deployables (section 3.2), places each deployable on its settings
   platform or its target's, and checks that the platform runs its
   language or dialect and accepts its settings.
3. It asks each platform for the deployable's name and address, derives
   the edges and finds their connectors, numbers each server's rollout
   wave from its calls, and binds every config field.
4. It calls each edge's `Connect` in edge order. When every one succeeds,
   it calls each deployable's `Lower` in name order, then the DNS
   platform's `Lower`, and merges their nodes. Every value a platform,
   connector or DNS platform returns is read through its JSON form, so
   what resolution accepts is what `environment.json` reads back.
5. It runs the graph checks of validation level 3: every dependency and
   referenced output names a node, every referenced parameter is
   declared, there is no cycle, every node's properties validate against
   the schema a registered target or DNS platform holds for its type, and
   every inherited node is a node of the same type in the parent
   environment, which it resolves for the check.
6. It orders the deploy (section 5.3). A node lands in its phase, or in a
   later step when one of its dependencies does. A server's own rollout
   nodes must land in its wave, and a database's nodes in infrastructure,
   before its migration. Migrate steps name the databases and hold no
   node, so the migration runner slots in there. No step applies an
   inherited node: the parent environment owns it.
7. It runs the target's policy rules.

Each failure carries a code, and `internal/stack/errors.go` lists them
all. The checks of section 5.2 have one each: `unbound-field`,
`unknown-env-key`, `secret-literal`, `kind-mismatch`, `unrealizable`,
`no-connector`, `expose-not-server` and `policy`, and the check section
9.3 adds has `unreachable-edge`. A site that calls an unexposed API is
`site-calls-unexposed` (D55), and an http edge across providers to an
unexposed server `cross-provider-unexposed` (D63). Malformed declarations,
unknown names and values that fail a schema have their own codes. So do
three failures section 5.2 does not list:

- an API with several DB dependencies and no `authDb`
  (`ambiguous-database`);
- a cycle of calls between servers, which no callee-first order serves
  (`call-cycle`);
- a config field that two types declare for one server, or that a derived
  field takes (`field-collision`).

Errors from a platform, connector or DNS platform are `lowering`, and the
graph checks are `graph`.

`stack.Write` puts the result at
`<output-root>/stack/<stack>/<environment>/environment.json`. Fields come
in the order the IR declares them and map keys are sorted, so a wiring
change reads as a diff.

## 7. The gcp target

`extensions/gcp` builds this section: the target, its Cloud Run, Cloud
Run job, Cloud Run worker pool (D53), Cloud SQL, Cloud Storage and site
platforms, their connectors, the Cloud DNS platform, the policy rules, the
pinned provider schemas (section 6.4), at pulumi-gcp 9.37.1, bootstrap
with the target's Secret Manager store and state bucket (section 7.3),
image builds on Cloud Build, the migration job (section 8.4, D46), a job's
run on demand (section 8.7, D52), and a site's publish to its bucket
(section 8.10, D55). Its golden environments resolve the acme-shop stack
of section 4.1, shop-orders' job and worker, shop-api's bucket and the
site shop-web included, in a staging, a production and a parameterized
preview environment, and the stack with shop-api written in Rust and no
bucket (D57).

### 7.1 What the engineer enters

- `project` and `region`, which are required, and `production: true` for
  an environment the production defaults (section 7.5) and policy rules
  (section 7.6) apply to;
- `projectNumber`, which bootstrap records (section 7.3) and a person may
  correct later. The generated CI needs it (section 11.3): Workload
  Identity Federation names its provider by the project's number, which no
  other value gives;
- `domain`, which is optional, and its DNS platform: Cloud DNS by default,
  or Cloudflare with the zone's name (`zone`) and identifier (`zoneId`),
  and an API token that bootstrap asks for (section 6.9). Cloud DNS
  writes into the managed zone that holds the domain. The zone is named
  after the domain with its dots as hyphens unless `zone` names it, and
  lives in the environment's project unless `project` names another;
- `telemetry`, which is optional and turns trace export on for every
  server, job and worker (section 8.11, D67, amended): `{}` exports to
  Cloud Trace, `endpoint` names an OTLP/HTTP collector instead,
  `sampleRatio` samples that share of the traces that start in a
  deployable, and `headersSecret`, beside an `endpoint`, names a stack
  secret (`<Type>.<FIELD>`) whose value is the collector's headers
  (section 8.11, #644). A server's, job's or worker's `telemetry: false`
  or `true` turns its own export off or on;
- `resourceNames`, which is optional: `stack`, the default, names each
  resource after its deployable or the stack, and `environment` puts the
  environment's name after that, in kebab case, so two environments of one
  stack can share a project (section 7.2);
- secret values, through `stack secrets set`.

Bootstrap reads the GitHub repository from the git remote.

### 7.2 Realization

| Stack concept | gcp |
| --- | --- |
| database | a Cloud SQL Postgres instance with IAM database authentication on, which refuses a connection that does not come through a Cloud SQL connector, and a database per hosted schema; a migration job |
| server | a Cloud Run service with its own service account, which holds the Cloud Trace agent role when the server exports its traces to Cloud Trace (section 8.11); the config in environment variables, a derived field as one variable per member of its value; CPU allocated only while an instance handles a request, unless `cpuAlwaysAllocated` keeps it (section 7.5); a startup probe on the entrypoint's `GET /readyz` (section 8.1), every 5 seconds for up to two minutes, so an instance takes traffic once its databases answer, and a liveness probe on `GET /healthz`, every 15 seconds, which restarts an instance after three misses in a row |
| job | a Cloud Run job (`gcp.cloudrunjob`) named after the deployable, for a job in Go, TypeScript or Rust (D65), with its own service account, which holds the Cloud Trace agent role when the job exports its traces to Cloud Trace, and the config, secrets, Cloud SQL volume and VPC egress a server of its API takes; one task, which runs the image to its end, with the job's timeout for each try and the job's retries, at most the 10 Cloud Run allows (D52) |
| schedule | for a job whose environment runs a schedule, a Cloud Scheduler job named as the job is, in the environment's region, on the job's cron in its time zone, which POSTs to the Cloud Run Admin API's `jobs/<job>:run` with an OAuth token for the job's own account; that account holds `roles/run.invoker` on that job alone, which grants it `run.jobs.run`. A job whose schedule is off has neither, and runs only on demand |
| bucket | a Cloud Storage bucket (`gcp.storage`, D54) named `<project>-<stack>-<bucket>`, since a bucket's name is global, in the environment's region, with uniform bucket-level access, so IAM alone admits a reader, and public access prevention enforced; versioned when the settings say so (section 7.5). Only a member of a parameterized environment sets `forceDestroy`: its bucket is its own, which its destroy empties, where any other bucket keeps its objects and a destroy fails on it |
| memoryStore | a Memorystore for Valkey instance (`gcp.memorystore`, D75, section 8.12) named `<project>-<stack>-<store>`, in the environment's region: `VALKEY_8_0`, cluster mode disabled, one shard, transit encryption `SERVER_AUTHENTICATION`, authorization `IAM_AUTH`, persistence and deletion protection off; its node type and replica count from the settings (section 7.5). It creates its own Private Service Connect endpoint on the environment's network, under a service connection policy for Memorystore (`network.memorystore`, service class `gcp-memorystore`) whose endpoints take addresses from a subnet of their own (`network.memorystore-subnet`, `<stack>-memorystore`, `10.8.16.0/24`); every store of the environment shares both |
| worker | a Cloud Run worker pool (`gcp.cloudrunworker`) named after the deployable, for a worker in Go, TypeScript or Rust (D65), with its own service account, which holds the Cloud Trace agent role when the worker exports its traces to Cloud Trace, and the config, secrets, Cloud SQL volume and VPC egress a server of its API takes; no port, no URL and no IAM of its own, since nothing calls it; manual scaling to the worker's instances, zero when the environment turns it off, so the pool and its pinned image stay; `WORKER_CONCURRENCY` set to its concurrency; `cpu`, one or more, and `memory` (D53). A worker whose grace is ten seconds or more is refused, since Cloud Run kills an instance ten seconds after SIGTERM |
| sql edge | `roles/cloudsql.client` and `roles/cloudsql.instanceUser` for the server's, the job's or the worker's account, held to the edge's instance by an IAM condition; an IAM database user, which the migration job gives read and write privileges; the Cloud SQL connection, which the connector derives (instance connection name, database, IAM user) and the service, the job or the worker pool mounts at `/cloudsql`. The same for a Rust server, job or worker, which dials the mount's socket as the IAM user (section 7.4, D57, D65) |
| http edge | `roles/run.invoker` on the callee for the caller's account; the callee's `run.app` URL in the caller's config, with a Google ID token for the callee's custom audience, its full resource name `//run.googleapis.com/projects/<project>/locations/<region>/services/<service>`, as the service credential, since the service's own callers field cannot reference its URL; every service lists its resource name in `customAudiences`. The callee's callers field gets Google's issuer and keys, and the caller's service account by its email (section 9.2): a job's, as a caller that serves its API |
| bucket edge | `roles/storage.objectUser` on the bucket alone for the server's, the job's or the worker's account, which reads, writes, lists and deletes its objects and changes nothing of the bucket, and `roles/iam.serviceAccountTokenCreator` for that account on itself, which IAM's `signBlob` asks of an account that signs a URL as itself; the bucket's name, which the connector derives, with no credential, since the client takes the workload's own from the metadata server. A Rust server's, job's or worker's edge lowers as a Go one's: its runtime's `gcs` asks the metadata server for the token and signs through `signBlob` (D54) |
| memoryStore edge | `roles/memorystore.dbConnectionUser` for the server's, the job's, the worker's or the deriver's account, granted on the project and held to the edge's instance by an IAM condition on its resource name, since Memorystore has no IAM policy per instance; Direct VPC egress for the workload, as a calling server has; the store's `rediss://` URL at its endpoint's address and port, the first certificate of the instance's managed server CA chain as `ca`, and `auth: iam`, which the connector derives with no credential: each new connection sends an access token for the workload's account from the metadata server. The same for Go, TypeScript and Rust (D75) |
| internal server | internal-only ingress, with Cloud Run's invoker check on; callers also send the token in `X-Serverless-Authorization`, which the check reads |
| calling server, job or worker | Direct VPC egress for all its traffic through the environment's network: a VPC, a subnet with Private Google Access, and Cloud NAT so the internet stays reachable. A job or a worker runs apart from every server, so it reaches each API its API calls this way, one its API's server serves too |
| exposure | a global external Application Load Balancer per exposed server, with a Google-managed certificate from Certificate Manager on a host under the domain, authorized by a DNS record, and the records written by the environment's DNS platform (section 6.9); the service takes traffic from the load balancer only, with the invoker check off. Without a domain, the `run.app` URL, open to all traffic. The server's public address is `https://<server>.<domain>`, or without a domain its `run.app` URL |
| site | a Cloud Storage bucket per site, `<project>-<site>`, in the environment's region, with uniform access and readable by `allUsers`, which a backend bucket needs; a backend bucket over it with Cloud CDN, which keeps each object as its `Cache-Control` says; and a global external Application Load Balancer whose URL map, in the site's rollout step, rewrites every path to the prefix of the files it serves and `/` to their `index.html`, and serves the fallback with 200 for a 404 (section 8.10). With a domain, a certificate for `<site>.<domain>` as an exposed server has, and `https://<site>.<domain>` is the site's origin; without one, HTTP on port 80 at the load balancer's address, which is the origin, since a certificate needs a host |
| site edge | the server's public address in the site's config, and the site's origin in the server's CORS field (section 3.4). No grant: the server is exposed, with its invoker check off |
| secret | a Secret Manager secret named `<Stack>-<Type>-<FIELD>`, an accessor grant to each reading server's, job's or worker's account, and an environment variable that references its latest version |
| image | a server's, a job's or a worker's, built by Cloud Build, pushed to the Artifact Registry repository named after the stack and deployed by digest; the graph holds the image's repository path, and the deploy pins the digest it built |
| parameter | names suffixed with the parameter and its value (`shop-api-pr123`); a database per value (`shop_db_pr123`) on the parent's instance, whose secrets and network the member also inherits; a bucket per value, which the member's destroy empties; a memory store shared with the parent, whose names the member's own name (`pr123`) prefixes and whose destroy deletes nothing |

A caller reaches every callee at its `run.app` URL, exposed or not, from
inside the VPC. Cloud Run counts a request from a VPC as internal, which
an internal server's ingress requires and a server behind a load balancer
accepts, so no caller waits on a load balancer the exposure step applies
last. A call to an API the same server serves stays on loopback, with no
grant and no credential from the connector; the server signs it with its
own loopback key (section 9.2).

Each exposed server gets a load balancer of its own, and so does each
site. A platform lowers one deployable, so it cannot write the host rules
of a load balancer the environment's exposed servers would share; sharing
one waits for a lowering that sees the whole environment. A member of a
parameterized environment gets its own site bucket and load balancer, as
it gets its own exposed servers.

A schedule runs as its job's own account, which may run that job and no
other. An account per stack, with a grant on each job, could run every job
of the stack's environments in the project; an account per schedule would
add an account, whose id must fit 30 characters beside the job's, to do
what the job's account may do already. The job's account holds what the
job's runs reach, so letting it start a run adds no reach. Cloud
Scheduler's service agent mints the token, through the role Google gives
it when the project enables Cloud Scheduler, and `deployer`, which names
the account in the scheduler job, acts as it through
`roles/iam.serviceAccountUser` (section 7.3). Cloud Run starts an
execution each time the schedule fires, whether or not the last has
ended, where `stack dev` skips a run that comes due while the last goes
on (section 8.7): a job whose run may outlast its interval keeps its runs
apart itself.

Two environments of one stack in one project would make each of these
under one name, the accounts, the instance, the buckets, the secrets, the
network and the load balancers' nodes among them. Under `resourceNames:
"environment"` each of an environment's names holds the environment's:
`shop-api-staging`, `shop-api-preview-pr123`, `shop_db_staging`,
`<project>-<stack>-<bucket>-staging`, `<stack>-staging` for the network,
`<Stack>-staging-<Type>-<FIELD>` for a secret. One over its limit shortens
the part before the environment's name. A member of a parameterized
environment names what it inherits as its parent does, from the parent's
name and values. What bootstrap makes (section 7.3) is the project's and
keeps its names, and a host stays `<deployable>.<domain>`, since the domain
is the environment's own. The setting is opt-in because a resource with
another name is another resource: turning it on replaces every resource of a
deployed environment, its databases included. The target's `Conflicts`
hook compares each pair of a stack's environments and says which names, or
which host, both would take; the build, `check`, `stack plan` and `stack
deploy` print it as a warning, since a stack may declare two environments
and deploy one. The `gke` target's hook says the same of the Google
Cloud resources two environments in one project would both make, and of
workloads under one name in one namespace of a cluster. It has no
`resourceNames`, so its way out is a project, or a namespace, for each.
It also names the IAM grants two environments, or the members of a
parameterized one, would each make to an account they adopt. Google Cloud
holds equal grants as one and the provider deletes it for whichever asks
first, so the way out is an account for each, one owner outside both
(`existingWorkloadIdentity`), or the grants a member inherits (section 5.4).

Every node sets its `project`, so the provisioner needs no provider
configuration, and the network lives in the environment's graph rather
than in bootstrap, since the edges decide whether there is one.

### 7.3 Bootstrap

`superschematic stack bootstrap <environment>` runs once per project with
owner credentials (application default credentials), and is safe to run
again: each step creates what is missing and leaves the rest.

1. It enables the APIs the deploy and the environment's graph use: those
   of the state, the images and their builds (Artifact Registry, Cloud
   Build and Cloud Logging), the accounts and Workload Identity
   Federation, Secret Manager, and Cloud Run, Cloud SQL, Compute Engine,
   Certificate Manager, Cloud DNS and Cloud Scheduler as the graph's
   resource types need them, Cloud Run with any database for its migration
   job, Cloud Scheduler for a job's schedule (D52), Memorystore and
   Network Connectivity for a memory store's instance and its service
   connection policy (D75), and, with Cloud Run,
   the Telemetry and Cloud Trace APIs, which a deployable that exports to
   Cloud Trace uses (section 8.11), whether or not this environment
   exports, since another in the same project may. An API
   enabled moments ago can refuse calls as one the project has not
   enabled, so each later step retries such a refusal for up to five
   minutes.
2. It creates the state bucket and the KMS key directly, since Pulumi needs
   them before it can run: the bucket `<project>-superschematic-state`,
   with uniform access, public access prevention and object versioning,
   and the key `pulumi-state` in key ring `superschematic`, in the
   environment's region. Pulumi keeps its state in the bucket, encrypted
   with the key, and the deploy manifests sit beside it (section 11.2).
   The bucket gets a lifecycle rule, on a bucket that exists already
   too, which deletes the build contexts under `superschematic/builds/`
   and the migration job documents and plans under
   `superschematic/migrations/` once they are 30 days old, live and
   noncurrent versions alike. A deploy writes each of them just before
   the build or the execution that reads it, every time it needs one, and
   never reads one again: it compares a context's digest with the one the
   manifest records, and the builder finds an image by its tag and
   uploads a context again for a build it runs (section 11.2), so a
   deleted context costs nothing. A second rule deletes the results of
   `stack queue` under `superschematic/queue/` a day after they were
   written, which the command deletes itself once it has read one
   (section 8.8). Pulumi's state and the manifests have no rule, and the
   bucket's other rules stay as they are.
3. It applies a bootstrap graph through the provisioner, in a Pulumi
   project of its own, `<stack>-bootstrap`, with a Pulumi stack per GCP
   project:
   - an Artifact Registry repository named after the stack, in the
     environment's region;
   - a `deployer` service account and a read-only `planner` one,
     `<stack>-deployer` and `<stack>-planner`, each with its project roles
     and its use of the state bucket and the key. `planner` reads every
     resource and IAM policy a preview refreshes and sees whether a secret
     has a value, without reading one; it writes objects in the bucket,
     since a preview takes the stack's lock. `deployer` also runs Cloud
     Build builds and the migration job, as the next two accounts, and
     reads a failed execution's stderr with the Logs Viewer role. It
     applies a job's schedule with Cloud Scheduler's admin role, the role
     that creates, updates and deletes scheduler jobs, and runs a job's
     executions for `stack run` with the Cloud Run admin role it applies
     the job with (D52). It holds Storage Admin to create a Bucket
     service's buckets, set their IAM and empty a parameterized member's
     on its destroy (D54), and to create a site's bucket and its grant to
     `allUsers` and publish the site's files (D55): no narrower predefined
     role creates a bucket and sets its policy, and IAM checks a bucket's
     create on the project, where a condition on the bucket's name cannot
     narrow it. It holds Memorystore's admin role, which creates, updates
     and deletes a memory store's instance, and Network Connectivity's
     consumer network admin role, which creates the service connection
     policy on the environment's network (D75): Memorystore's editor role
     neither creates nor deletes an instance, and an instance has no IAM
     policy of its own to narrow a grant to. A memoryStore edge's
     conditional project grant is one `resourcemanager.projectIamAdmin`
     already sets, and `compute.networkAdmin` already makes the
     endpoints' subnet;
   - a `builder` account, `<stack>-builder`, that image builds run as
     (section 11.2): it pushes to the stack's repository, writes its
     logs, and reads the build contexts in the state bucket, under
     `superschematic/builds/`, and nothing else of it;
   - a `migrator` account, `<stack>-migrator`, that the migration job runs
     as (section 8.4): it holds the Cloud SQL client and instance user
     roles, and reads the job documents and plans in the state bucket,
     under `superschematic/migrations/`, and nothing else of it; it may
     create objects under `superschematic/queue/<stack>/`, the results
     of `stack queue` (section 8.8), and neither read nor replace them. Its IAM
     database user is a node of the environment's graph, on each Cloud
     SQL instance, since an instance is not there at bootstrap;
   - Workload Identity Federation for the GitHub repository the git remote
     names: a pool, a provider for GitHub Actions' tokens that admits only
     that repository, and the right of each account to be used from the
     jobs of the generated CI that sign in as it (section 11.3), and from
     no other run of the repository (D69). The provider maps the token's
     `event_name`, and `deploy_environment`: the GitHub environment a
     `push` or `workflow_dispatch` run of the CI branch runs in, read from
     the end of GitHub's default subject for a job in an environment,
     `repo:<owner>/<repo>:environment:<name>`, and empty for every other
     run. The branch is the stack's `outputs.ci.github` branch, `main`
     unless set. Bootstrap reads the stack's environments on gcp that
     share the project: `planner` admits a pull request's runs when one
     of them has no parameter, for its `plan` job; `deployer` admits the
     branch's runs in the GitHub environment of each one without
     parameters, for its `deploy` job, and a pull request's runs when one
     has a single parameter, for its `preview` job. An environment with
     more parameters has no CI job and admits nothing. A pull request's
     run can so act as `deployer` only in a project a preview deploys to,
     and bootstrap refuses a `production` environment in such a project.
     A pull request's run is admitted through `stack_pull_request`, which
     the provider maps only for a `pull_request` run of the stack's
     workflow, `<install>/<Stack>.yml` (`.github/workflows` unless
     `outputs.ci.github.install` says otherwise), at the pull request's
     own ref, for a pull request into the CI branch: another workflow's
     pull request runs, whose steps may ask GitHub for a token too, and
     pull requests into other branches sign in to nothing (#646). Each
     pull request's run signs in as a principal of its own,
     `pull_request:refs/pull/<n>/merge:run:<run id>`, which Cloud Audit
     Logs name beside the account it acts as; GitHub's subject is the
     same for every pull request of the repository. There is one
     `planner` per project and not one per pull request: every pull
     request's plan reads the same resources, so an account each would
     hold the same roles, and no run that bootstrap or a pull request
     starts could create one that a pull request does not control.
     A repository whose OIDC subject template GitHub was told to change
     gives `deploy_environment` another value, and its deploys sign in to
     nothing until it is the default again. Without a GitHub remote it is
     left out, `--repository` names one, and `--repository ""` leaves it
     out. A project bootstrapped before D69 lets any run of the
     repository act as either account: run bootstrap again, for any
     environment in the project, to replace those bindings. One
     bootstrapped before #646 admits every pull request run of the
     repository through `event_name` until bootstrap runs again.
4. It creates the secret of each platform credential the environment
   needs (a DNS platform's API token, section 6.9) in Secret Manager,
   where only `deployer` and `planner` can read it, and asks for each
   value it lacks, with the terminal's echo off. Environments may share a
   credential, so its secret is not in the bootstrap graph, whose next
   apply for another environment would delete it, and a credential asked
   for once is not asked for again.
5. It records the project's number in the schema, as `projectNumber` in
   the `gcp` values of the environment that declares `project`, so an
   environment that inherits its project inherits the number too. It
   writes the value when the schema has none, writes it again when it
   differs and says so, and leaves the file alone when it matches. In a
   TypeScript schema it changes only that property's text, through the
   compiler's syntax tree; for a JSON or YAML schema it prints the value to
   add (D47).

The bootstrap graphs of Staging's project, which Preview shares, and of
Production's are checked in as goldens,
`extensions/gcp/testdata/golden/bootstrap/Staging.json` and
`Production.json`, and validate against the pinned schemas like any
graph. The network a calling server's Direct VPC egress needs is not in
them: it is in the environment's graph, which lowers it only when an edge
needs it (section 7.2).

Environments that share a project share its bootstrap, so they share a
region. The core drives bootstrap through the target's `Bootstrap` seam,
and the gcp target reaches Google Cloud through its `Cloud` interface,
over the client libraries, which a test replaces with a fake.

### 7.4 Database connections

Where the server's language has a Cloud SQL connector (Go, TypeScript),
connections use IAM database authentication through it, so there is no
password. A Rust server, whose language has none, uses IAM database
authentication too, over the socket of the Cloud SQL mount Cloud Run
provides (D57). A platform without IAM authentication would generate a
password into Secret Manager instead. The server's database field is the
same in every form (section 3.4).

The sql connector derives the Cloud SQL connection (section 7.2), with the
same grants and IAM database user whatever the language. The generated Go
entrypoint dials it with the Cloud SQL Go connector,
`cloud.google.com/go/cloudsqlconn`, under pgx: IAM database
authentication, the instance's public IP, which the instance admits only
through a connector, and a certificate refreshed when a dial needs it
rather than in the background, since Cloud Run throttles an instance's CPU
between requests (section 8.1). A TypeScript entrypoint dials it with
`@google-cloud/cloud-sql-connector` (section 8.6, D51). A Rust one
connects over `/cloudsql/<connection name>`, the socket of the volume every
workload with a sql edge mounts, as the IAM user, with an access token from
the metadata server as the password, fetched for each new connection
(D57). An IAM database user starts with no privileges in its database; the
migration job grants them (section 8.4, D46).

### 7.5 Defaults

The target sets defaults that `settings` can override:

- one service account per server, per job and per worker;
- deletion protection on production databases (`deletionProtection`);
- a zonal instance unless `highAvailability` is set, on the
  `db-custom-1-3840` tier of the Enterprise edition (`tier`), running
  Postgres 16, the version CI tests against (`version`), with backups on
  and point-in-time recovery in production;
- one CPU, 512 MiB and no minimum instances per server (`cpu`, `memory`,
  `minInstances`, `maxInstances`, `concurrency`), one CPU and 512 MiB
  per job's task (`cpu`, `memory`), and one CPU and 512 MiB per instance
  of a worker's pool (`cpu`, `memory`), whose instances and concurrency
  are the core's settings (section 8.8);
- a server's CPU allocated only while an instance handles a request
  (`cpuAlwaysAllocated`);
- a bucket with object versioning off (`versioning`) and no lifecycle
  rule, unless `deleteAfterDays` deletes each object that many days after
  it was written (D54), and no CORS rules, unless `cors` names some
  (D148);
- a memory store on one `SHARED_CORE_NANO` node (`nodeType`) with one
  replica (`replicas`, 0 to 5) (D75);
- logs to Cloud Logging, and no trace export unless the environment's
  `telemetry` or the deployable's turns it on (section 8.11, D67,
  amended).

Cloud Run allocates a service's CPU only while it handles a request, and
bills its instances for that time and their starts and stops, unless the
service sets its resources, as every server's does for `cpu` and
`memory`: then only `cpuIdle` keeps that, and without it each instance
keeps its CPU and is billed for its whole life. The Cloud Run platform
sets `cpuIdle` unless the server's settings set `cpuAlwaysAllocated:
true`, for a server that works between requests, in goroutines of its own
or on the warm instances `minInstances` keeps. Cloud Run takes a `cpu`
below 1 only with `cpuIdle`. A job's task always has its CPU (D30,
amended), and so does a worker pool's instance, which claims between
messages, so a worker's `cpu` is one or more (D53).

### 7.6 Policy rules

- `production-databases-highly-available`: in an environment whose values
  set `production`, every Cloud SQL instance it creates is regional.
- `nothing-public-unless-exposed`: nothing admits the public on behalf of
  anything but an exposed server or a site. It refuses an internal
  server's service that takes outside traffic or turns its invoker check
  off, a load balancer's address or forwarding rule, a grant to `allUsers`
  or `allAuthenticatedUsers`, and an instance that authorizes `0.0.0.0/0`.
  A job is never exposed, so a grant that lets anyone run it is refused
  too. A site is always exposed, so its load balancer and its bucket's
  grant to `allUsers` pass.
- `buckets-never-public`: a Bucket service's bucket is private (D54). It
  refuses one without uniform bucket-level access or with public access
  prevention not enforced, and a grant on one to `allUsers` or
  `allAuthenticatedUsers` on behalf of any deployable, an exposed server
  included, which `nothing-public-unless-exposed` admits. A browser
  reaches a bucket's objects through signed URLs. A site's own
  bucket is no Bucket service's, so this rule leaves it to
  `nothing-public-unless-exposed`.
- `memory-stores-tls-and-iam`: a Memorystore instance has transit
  encryption `SERVER_AUTHENTICATION` and authorization `IAM_AUTH` (D75),
  so each client verifies it over TLS and authenticates as its own
  account. A rate limit's key names a client, so no store goes without
  either, whatever deployable owns it.

## 8. Generated build and runtime

### 8.1 Server entrypoint

A generator per server language writes each server's entrypoint when its
stack builds. The Stack kind's `server` generator
(`internal/generator/servergen`) reads the stack's servers, which no
environment changes (`stack.Servers`), and writes a Go module per Go
server at `<output-root>/server/<stack>/<server>/`, holding `main.go`,
`go.mod` and a Dockerfile (section 8.2), and in the same pass a package
per TypeScript server at the same place, which Bun runs (section 8.6,
D51), and a crate per Rust server there, a member of the output root's
Cargo workspace, whose `main.rs` does what `main.go` does below on tokio
(section 8.6, D57). A server takes its name in the stack: a declared
server's class name, or the API service a default server serves. Each job
of a Go API gets a module of its own beside them, under its deployable's
name (section 8.7). The output root's `server/<stack>` directory holds
only what the last build wrote.

`main` reads its whole configuration from the environment, and:

- loads each served API's `EnvConfig` with `LoadEnvConfig`: its
  `@envVars` settings and its derived fields (section 3.4);
- opens one pgx pool per database, shared by every API on it, from the
  database field: a connection string, or a Cloud SQL connector
  configuration, which the pool dials through the Cloud SQL connector,
  logging in as the IAM database user with no password (section 7.4). A
  pool connects when first used, so the server starts while its database
  is not up;
- builds one Go SDK client per API called, shared by every API that calls
  it, from the callee's `ServiceEndpoint`. The client sends the service
  credential the endpoint names, from the Go HTTP runtime's sources
  (section 9.6), and forwards the end user of the request on each call's
  context (section 9.4);
- calls each implementation's constructor with its `Deps`, and its
  `AuthMiddleware`, `PayloadDecryptor` and `NewManualRoutes` where the
  API's generated `Config` takes them (section 8.5);
- registers each API's routes on a router of its own, a
  `@manualRouteRegistration` operation's among them, with the handler
  `NewManualRoutes` built behind the middlewares its route would have as
  any other (D51), and hands each request to the API whose router
  registers its method and path. The build refuses two served APIs that
  register one method and path, path parameters matched whatever their
  names, a manual route included. The routes every API registers, its
  index, OpenAPI document and docs, answer for the first API by name;
- answers `GET /healthz` while the process runs, and `GET /readyz` while
  every database answers a ping and the server is not shutting down;
- listens on `$PORT`, 8080 when unset, logs JSON through zap, and on
  SIGTERM or SIGINT stops taking requests and gives those in flight 10
  seconds to finish;
- sets no idle timeout on its `http.Server`, so it keeps an idle
  connection open until the client closes it, and states no `Keep-Alive`.
  The HTTP runtime's `middleware.KeepAliveHint` is around the handler, and
  `RegisterRoutes` adds it to each API's router: it states the idle
  timeout of the server that serves a request in `Keep-Alive: timeout=N`,
  and nothing for a server without one. So a `main` of the engineer's own
  that sets `IdleTimeout` on its server states the value it set. A
  generated SDK keeps an idle connection for 30 seconds at most either
  way.

An API whose operations have a service clause also takes a service
authenticator, a `serviceauth.Verifier` over the API's callers field
(section 9.2), which `serviceAuthenticator` in `serviceauth.go`, beside
`main.go`, builds with `stackconfig.LoadCallers`. The server refuses to
start without the field, and where no other server calls the API it starts
with no issuers and refuses every service credential.

An API whose server authenticates with the identity runtime (D50) takes
the identity service in place of an auth middleware. The entrypoint builds
one identity store per database such an API reads, over the database's
pool (`database/sql` through `stdlib.OpenDBFromPool`, the Postgres
dialect, the descriptor constant of the database's Go types), and each
API's service with its generated `NewIdentity`, from the config
`identityConfig` in `identity.go` reads from the API's identity config
field: JSON, the runtime's defaults when unset, and a refused config stops
the server. The implementation writes no auth middleware. A preflight
goes to the router that registers the method it asks about, whose CORS
middleware answers the trusted origins, a preflight the site's CORS hands
on included (section 8.10).

`run` calls the HTTP runtime's `telemetry.Start` first, with the server's
name, its stack and its kind, and defers the function it returns, which
flushes the spans still buffered once the server drains. Export is on only
when the environment names an OTLP endpoint (section 8.11, D67): then the
handler is wrapped in `telemetry.Handler`, a server span per request but
the probes, and each client's `Transport` is `telemetry.Transport`, a
client span per call that carries the trace context. Off, both are what
they wrap. What the client's wraps is its SDK's `SharedTransport()`, which
keeps an idle connection for less than the idle timeout the callee states.

A generated server opens no engine (D103's step 7). A DB service has no
engine types: a table's behaviors run through its repositories, in the
server's own transactions, its deadlines and change queue in its API's
`@behaviorWorker`, and no API mounts the engine's routes.

The engineer writes the implementation of each served API, and nothing else
(section 8.5). The entrypoint calls each implementation's constructor with
its `Deps`. A mismatch between the code and the generated signature fails
to compile at level 2 of section 10.

`go.mod` requires each generated module, runtime module and
implementation module the server builds from, and a replace points each
at its directory. superschematic writes no `go.sum`: the build runs with
`-mod=mod`, which fills it. `go mod tidy` would also resolve the imports
of the tests of the implementation's module, such as an SDK a test calls
its API through, which the server's `go.mod` does not replace.

Only a server that some environment places on Cloud SQL links the Cloud
SQL connector, whose Google modules (auth, the Admin API client, gRPC)
no other server should carry. The servers do not depend on an
environment, but the build knows the stack's environments: the `server`
generator resolves each, as `stack` does, and a server whose database
some environment's sql edge connects with a `cloudSql` value gets
`cloudsql.go` beside `main.go`, and its `go.mod` requires
`cloud.google.com/go/cloudsqlconn`. Its `connect` hands a Cloud SQL
configuration to `connectCloudSQL`, in `cloudsql.go`, and a connection
string to pgx as before, so one binary runs locally and on gcp. It builds
one dialer, which reads the application default credentials, when its
first Cloud SQL database connects, and its pools still connect on first
use, so `/readyz` reports a database the connector cannot reach. Any
other server refuses a Cloud SQL configuration at startup and says to
build the stack again.

### 8.2 Container image

A generated Dockerfile per server, and per job (section 8.7), builds the
entrypoint and the implementations together. Its build context is the
repository root, the parent of the schemas root, after the stack's
services are built, unless the naming file's `[paths] build_context`
names a directory above it, as `examples/acme-shop` does to reach the
runtime modules of its checkout:

```sh
docker build -f schemas/dist/server/shop-stack/Storefront/Dockerfile .
```

`Dockerfile.dockerignore` beside it cuts the context down to the
directories the build reads: the server's module, the generated modules,
the runtime modules and the implementations' modules that the server's
`go.mod` replaces with a directory, and the superscalar checkout when the
image builds from one. A server whose modules lie outside the build
context gets no Dockerfile, and the build says why.

The generated Go code links superscalar's static archive through cgo (D3),
so the binary cannot be a `CGO_ENABLED=0` build, and a server whose
database declares a version graph links the version graph's archive too.
No Go module the module proxy serves carries either, so they come from
one of two places (D47, amended):

- **A checkout.** With the naming file's `[paths] scalar_go` naming a
  superscalar checkout, a Rust stage builds superscalar's archive for the
  image's platform from it, with `tools.env`'s Rust release, the one the
  host's archives are built with, and a second stage builds the version
  graph's from the crate beside `[paths] versiongraph_go`. A Go stage
  puts each archive where its binding's cgo flags look.
- **The release.** Without `[paths] scalar_go`, as in a project that
  takes the runtime modules from the module proxy, the image takes the
  archives the release of superschematic that wrote the Dockerfile ships:
  `superschematic-archives_<version>_<platform>.tar.gz` beside the CLI on
  the release page, its archives built with one Rust release under `lib/`
  (superscalar's, the version graph's and the behaviors' core's, with
  its C ABI's header under `include/`; the engine's went with the engine,
  D103, #587). The release builds them before the CLIs and links each CLI with
  every platform's digest (`internal/release`), so the Dockerfile pins the
  digest for `linux/amd64` and `linux/arm64`. The Go stage downloads the
  tarball for its platform from `SUPERSCHEMATIC_RELEASE`, a build argument
  whose default is the release's page, checks it, and points
  `CGO_LDFLAGS` at it. The server's `go.mod` replaces each runtime module
  no `[paths]` key names, every version of it, with the module at the
  release: superschematic's at the release's tag and superscalar's Go
  binding at the version the release links, since the runtime modules
  require one another at versions only a checkout's replace resolves.
  Every generated Go module's `go.mod` pins the ones it reaches the same
  way, so each also builds on its own. A binary built from a checkout is
  no release, and one the release workflow did not build names no
  digests: neither writes a Dockerfile without `[paths] scalar_go`, and
  the build says why. Outside an image, `stack dev`, `stack run` and
  `superschematic env` fetch the same tarball for the machine's platform
  (section 8.3).

Either way the Go stage, on the Go release `tools.env` pins, builds the
server with `-mod=mod`, and the binary runs on distroless `cc`, which
holds the glibc and libgcc the archives need and nothing else, as a
non-root user.

A TypeScript server's Dockerfile builds superscalar's Node addon and
installs the Bun workspace, frozen to the lockfile the project commits
(section 8.6). A Rust server's builds the server's crate in the output
root's Cargo workspace with `cargo build --release --locked`, frozen to
the workspace's lockfile, which the project commits too, on `rust` at the
release `tools.env` pins, and runs the binary on distroless `cc` as a
non-root user (section 8.6).

**What a stack adds to an image (D144).** A generated Dockerfile is
written whole and never edited, so a workload that needs a program beside
its runtime, a headless browser, a PDF tool or fonts, asks for it in the
stack: `@stack`'s `images` name, per deployable that runs code, `packages`
and `extend`.

- **Where it is declared.** In `@stack`, beside `expose` and `origins`,
  as a list of `{ of, packages?, extend? }`, the deployable named as a
  settings element names one. An image serves every environment, so no
  environment's settings hold it: a setting per environment would make an
  image per environment. A default server has no class to hang a key on,
  and a job or a worker is named only beside its API's handle, so the
  list is the one place that names every deployable once.
- **`packages`** are Debian package names, with no version, option or
  shell word (`registry.CheckDeployableImage`). The final stage installs
  them with `apt-get install --no-install-recommends`, sorted, and removes
  the package lists. A TypeScript image's final stage is Bun's image, a
  Debian one, and installs them before it leaves root. A Go or Rust
  image's is distroless `cc`, which has no `apt-get`, so with packages it
  starts instead from `debian:trixie-slim`, the release its build stage
  links the binary against and distroless `cc` is built from, installs
  beside them what distroless held that the binary reads, the CA
  certificates and the time zones, and runs the binary as a user it makes with distroless's
  name and id, `nonroot`, 65532, in that user's home, `/home/nonroot`,
  which distroless's `nonroot` image starts in too, so a program that
  writes to its working directory may. Not taken: an arbitrary `RUN` line,
  which is a Dockerfile by another name.
- **`extend`** is the path of a Dockerfile the project owns, relative to
  the repository root. A deploy builds the generated image, then builds
  this file with the build argument `BASE` set to it
  (`registry.ImageBaseArg`), and deploys the result. Its context is the
  generated image's: the generated ignore file takes in the extending
  Dockerfile and, unless that is the context's root, the directory that
  holds it, so the file copies what lies beside it. The stack's build
  refuses a path that names no file. It is the escape hatch, and
  `packages` come first.
- **The seam.** A `registry.BuildRequest` names the extending Dockerfile
  in `Extend`, and the target's `ImageBuilder` runs both builds and
  returns the second image. The gcp target runs them as two steps of one
  Cloud Build: the generated Dockerfile, tagged for the build's own daemon
  alone, then the extending one, which is the image the build pushes.
- **Identity.** An image's identity is its build context's digest (section
  11.2). The generated Dockerfile holds the packages, and the context
  always holds the extending Dockerfile, whatever the ignore file says, so
  a change to either builds the image again. A context `stack prepare`
  wrote records the extending Dockerfile's path beside the generated
  one's.
- **Resolution.** Every environment's `environment.json` records the
  additions on the deployable (`image`). A deployable whose platform
  builds no image, a bundle on Cloudflare Workers or an environment's one
  binary, is refused as unrealizable when the stack adds to its image:
  ignoring the setting would deploy the workload without what it asked
  for. `stack dev` runs each deployable as a process on the host and
  installs nothing; as it starts it prints once what the stack adds to
  each image.

Not taken: a `CGO_ENABLED=0` binary on a static base, which no build of
the scalar library allows; the archives superscalar's own release
pipeline publishes, which it builds with its own Rust release and for
musl, while a server links them beside the version graph's archive, which
must come from the same Rust release; and building the archives from
source in every image without a checkout, which the release already
does once.

### 8.3 Local stack

`superschematic stack dev [<stack-service-dir>] [--environment <name>]`
runs an environment on the `local` target (`internal/stack/local`):

1. It builds the stack service and every service the stack reaches, each
   with its dependencies, the stack last.
2. It reads the environment the build resolved: `--environment`, or the
   stack's one environment on the local target.
3. It applies the deploy order (section 5.3) through the local provisioner,
   whose jobs step runs each job that runs on every deploy once, then
   stays in the foreground until Ctrl-C or until a server or a worker
   exits, running each job on its schedule meanwhile (section 8.7). The
   summary it prints names each server's and each site's URL, when each
   job runs, and the queue each worker handles (section 8.8).
4. It stops the sites, the servers and the workers, callers first, then
   the containers, which keep their data for the next run: the databases,
   and the buckets' objects. The memory store's container keeps nothing,
   since its Valkey runs with no persistence (D75). `--remove-data` removes the checkout's
   containers and their data instead, and no other checkout's;
   `--remove-database`, its name before the storage emulator joined
   Postgres, does the same.

| Stack concept | local |
| --- | --- |
| database | one Postgres container per environment and checkout, `superschematic-<stack>-<environment>-<checkout>-postgres`, from `postgres:16-alpine` unless the `postgresImage` value names another, or from `pgvector/pgvector:0.8.7-pg16` when a DB service of the stack has a vector column (D84); it publishes its port on 127.0.0.1 only and trusts every connection. A database per hosted DB schema, named after it in snake case (`shop_db`). A database whose DB services list sqlite first is instead a SQLite file per hosted DB schema, `databases/<database>.sqlite` under the environment's state directory, on `local.sqlite`, with no container (section 18.13, D64) |
| bucket | one fake-gcs-server container per environment and checkout beside Postgres's, `superschematic-<stack>-<environment>-<checkout>-storage`, from `fsouza/fake-gcs-server:1.56.1` unless the `storageImage` value names another, on plain HTTP and publishing its port on 127.0.0.1 only. It keeps its objects in the container's filesystem, and answers a browser's preflight from any origin, allowing the request headers of the `storageCorsHeaders` value beside its own (D148). A bucket per Bucket service, named after it (`shop-media`), which the provisioner creates through the emulator's JSON API (D54). A bucket a setting places on `local.directory` is instead a directory, `buckets/<bucket>` under the environment's state directory, with no container, whose edges derive `provider: local` and its absolute `root`; a Rust entrypoint that lists one is built with `--features bucket-local` (#1088) |
| memoryStore | one Valkey container per environment and checkout, `superschematic-<stack>-<environment>-<checkout>-memorystore`, on `local.valkey`, from `valkey/valkey:8.0.2-alpine`, the engine version `gcp.memorystore` pins, unless the `memoryStoreImage` value names another. It runs `valkey-server --save "" --appendonly no`, so it keeps nothing, with no TLS and no password, publishes its port on 127.0.0.1 only, and is ready once `valkey-cli ping` answers inside it. Every memoryStore deployable of the environment lowers to the same node, since each store's names start with its own name (D75) |
| migration | each run plans with `sqlmigrate` from the model the database recorded (`superschematic-migrate status --model`) to the schema's model, and applies the plan with `superschematic-migrate`, expand and contract back to back, since no server of the previous version runs. The runner is on `PATH`, or where `SUPERSCHEMATIC_MIGRATE` says |
| server | a Go process built with `go build` (with `-mod=mod`) from its entrypoint module at `<output-root>/server/<stack>/<server>` (section 8.1); a TypeScript one, `bun main.ts` in its entrypoint package at the same place, after one `bun install` at the output root, the root of the Bun workspace (section 8.6); or a Rust one, built with `cargo build --release --locked` in its crate at the same place and run from `target/release/<binary>`, the binary its `Cargo.toml` names (D57). Its environment is its bindings, a derived field as one variable per member (section 3.4), and `PORT`, with nothing of the shell's but `PATH`, `HOME` and a few like them, and its OpenTelemetry variables but `OTEL_SERVICE_NAME`, so trace export is off unless the shell names a collector (section 8.11). It is ready once it answers `/readyz`, and each of its lines is printed with its name in front |
| job | a process built and run as a server in its language is, from its entrypoint at `<output-root>/server/<stack>/<job>`: a Go binary, `bun main.ts` for TypeScript, or for Rust the binary its crate's `Cargo.toml` names, built with `cargo build --release --locked` into the target directory the environment's Rust servers share (D65). It has a server's environment and no `PORT`. It runs on its schedule, in its time zone, while `stack dev` waits, once after the rollout when its settings say `onDeploy`, and once with `superschematic stack run <environment> <job>`, each line of a run's output with its name in front. `jobs/<job>.lock` in the environment's state directory keeps a schedule's runs and `stack run`'s apart (section 8.7) |
| worker | a process built and run as a server in its language is, Go, TypeScript or Rust (D65), from its entrypoint at `<output-root>/server/<stack>/<worker>`, started in its rollout wave with the servers: the same `local:process/process:Process` node with no port, `kind: worker` and a readiness of `started`, so it is ready once it runs. Its environment is a server's with no `PORT` and with `WORKER_CONCURRENCY`, the concurrency the environment gives it. One process runs whatever its `instances`, none when the environment turns it off; each line is printed with its name in front, and its exit stops the environment, as a server's does (section 8.8) |
| site | built once, `bun run <build>` in its package at the naming file's `[implementation_paths] site` template after the workspace's install, then served from a file server of the provisioner's own on `http://127.0.0.1:<port>`: each file of its output, its config at `/__superschematic/config.json` with each API it calls at its loopback URL, and its fallback for a path that names no file. HTML files and the config are served `no-cache` and `no-store`, so a reload sees a rebuilt site (D55). A site whose config names a dev server (`site.dev`) is not built unless `stack dev --build-sites`: `bun run <command>` runs in its package with `PORT` its dev port (`site.dev.port`, or one derived as a server's), `SUPERSCHEMATIC_SITE_URL` its origin and `<API>_URL` each API's loopback URL, and once it answers on `localhost:<dev port>` a proxy of the provisioner's serves the site's port: the dev server, WebSocket upgrades among its requests, each API under `/api/<service>` with the prefix taken off, and the config with each API at that path on the page's origin. Its exit stops the environment, as a server's does (D82) |
| sql edge | `postgres://postgres@127.0.0.1:<port>/<database>?sslmode=disable`, or for a SQLite file `sqlite:<absolute path>`, a reference to the file's node's `url` output, which the provisioner resolves from the state directory |
| bucket edge | the bucket's name and the emulator's `http://127.0.0.1:<port>` as its endpoint, with no credential, which the Go, TypeScript and Rust runtimes' GCS implementations reach alike |
| memoryStore edge | the store's name, `redis://127.0.0.1:<port>/0` and `auth: none`, from a server, a job, a worker or a deriver in any language. The local target refuses a parameterized environment, so it names no member |
| http edge | the callee's `http://127.0.0.1:<port>`, with a `signed-token` credential (D37): `iss` and `sub` the caller's deployable, `aud` the callee's, signed with an Ed25519 key pair per calling and called server. A call between two APIs one server serves stays on loopback with no credential |
| site edge | the server's public address, its loopback URL, which is also its address. The server's CORS field lists the site's origin, `http://127.0.0.1:<port>` (D55) |
| secret | a line `<Type>.<FIELD>=<value>` in `<schemas-root>/.superschematic/local/<stack>/<environment>/secrets.env` |
| port | a server's or a site's `port` setting and the `postgresPort`, `storagePort` and `memoryStorePort` values, the same in every checkout, else a hash of the stack, the environment and the deployable, shifted within its range by the checkout's offset: 20000 to 22767 for a server or a site, 23000 to 25767 for the storage emulator, 26000 to 28767 for the memory store and 30000 to 32767 for Postgres, the same from run to run |
| checkout | `<checkout>` is six hexadecimal digits of a SHA-256 of the absolute path of the environment's state directory, `<schemas-root>/.superschematic/local/<stack>/<environment>`, its links resolved. Each container carries it as the label `superschematic.checkout`, beside `superschematic.stack` and `superschematic.environment`, and read as a number modulo 2768 it is the offset that shifts every default port of the environment. So two checkouts of a repository run one environment side by side, one checkout keeps its containers from run to run, and a checkout that moves starts new ones |

Every build of the CLI resolves a local environment in the checkout it
builds: the stack's generator hands the canonical schemas root to
resolution, which platforms see as `StackEnvironment.SchemasRoot`, so
`environment.json` names the checkout's containers and holds its ports,
and the build cache keys a stack by its checkout. A resolution with no
schemas root, a library's or a test's, names the containers
`superschematic-<stack>-<environment>-postgres` and derives the ports
with no offset, as before checkouts were told apart. A name longer than
63 bytes, a DNS label's limit, loses the end of its stack and environment
and keeps the checkout whole. Since the offset shifts every default port
of an environment alike, two of them meet in one checkout only where
they meet in every one, and `local-distinct-ports` says the same of the
environment wherever it resolves; only a port the environment sets can
meet a default one in some checkouts and not others. A container of the
environment an older superschematic created, which carries no
`superschematic.checkout` label, is left as it is: the provisioner runs
the checkout's own, prints the `docker rm --force --volumes` that removes
the old one and its data, and never removes it itself (D30, amended).

`<schemas-root>/.superschematic` holds what belongs to one machine: each
local environment's secrets file and the key pairs of its edges. It
ignores itself in git, and nothing in it reaches the output root.
`environment.json` and the rendered program name a secret by its ID and a
private key by a reference to its key pair node's `privateJwk` output,
which the provisioner reads when it starts the caller.

The provisioner renders `local.json` into
`<output-root>/program/<stack>/<environment>`: the containers, databases,
buckets, migrations, servers, workers, jobs and sites it runs. A
container may give its image a command and arguments, and says how the
provisioner knows it is ready beside its published port taking
connections: a command `docker exec` runs inside it (Postgres's
`pg_isready`), or a path it answers 200 on (the emulator's list of
buckets). Beside it are the models `stack dev` writes for it
(`models/<service>.json`), the plans it applies
(`migrations/<service>.plan.json`), the Go servers', workers' and
jobs' binaries it builds (`bin/`), and the Cargo target directory every
Rust server of the environment builds into (`target/`), which keeps the
compiled dependencies from run to run, where the server's own directory,
which each build of the stack empties, would lose them. A Rust server's
binary is its crate's one `[[bin]]`, or else its package's name; two Rust
servers whose crates name one binary are refused, since they would build
one file. A TypeScript server, worker or job has no binary: the
provisioner runs `bun install` once at the output root, whatever the
number of TypeScript servers and waves, then starts each with `bun
main.ts`, and runs a TypeScript job the same way. The
install is the one an engineer runs, not frozen: it writes the
workspace's lockfile, or brings the committed one up to date with the
packages the build wrote, so the lockfile follows the schemas through
`stack dev` (section 8.6). The default output root built for one
stack, as the first `stack dev` of one of several stacks in a fresh
clone leaves it, holds a partial workspace, whose root leaves out the
implementations and sites whose packages it lacks; that install runs
with `--no-save` and leaves the lockfile as it is. That install also
links the implementations, which lie outside the output root, to it.
Another output root, as `stack dev --out` builds, lists the mirrors of
its stack's implementations in their place (D65, amended), so its
install links only the mirrors and leaves the project's packages linked
to the default root. Each server runs in a process group of its own, so
Ctrl-C reaches `stack dev` first, which sends each server SIGTERM,
callers first, and SIGKILL ten seconds later.

A Go server, job or worker links superscalar's static archive, and the
version graph's and the behaviors' core's when it reaches them, through
cgo. With
`[paths] scalar_go` naming a checkout, cgo finds each archive beside its
binding, where `make setup` builds it. Without it, the Go modules come
from the module proxy, which carries no archive, so a release of
superschematic hands the local provisioner the archives it ships, as the
generated CI's `check` does (section 11.3): before the rollout, `stack
dev` downloads `superschematic-archives_<version>_<platform>.tar.gz` for
the machine's platform from the release's page, or the mirror
`SUPERSCHEMATIC_RELEASE` names, checks it against the digest the binary
names, and unpacks it into `superschematic/archives/<digest>` in the
user's cache directory (`os.UserCacheDir`), where later runs find it.
The request's `BuildEnv` then carries `CGO_LDFLAGS` with `-L` and its
`lib/`, after any `CGO_LDFLAGS` of the shell's, and every `go build` the
provisioner runs takes it, while the processes it starts do not. `stack
run` does the same for the job it builds. Nothing is fetched for an
environment without Go, for a naming file that renames superscalar's Go
module, which the release does not pin, or for a binary built from a
checkout, which pins nothing; a fetch that fails stops the run unless
`CGO_LDFLAGS` is set, which the builds then take as it is. A `go build`
run by hand takes the same flags from `superschematic env`, which
fetches the archives as `stack dev` does and prints `export
CGO_LDFLAGS=...` for a POSIX shell to evaluate, or with the variable's
name its value alone (D47, amended).

Policy rules refuse what a local environment cannot hold: a domain
(`local-no-domain`), parameters (`local-no-parameters`), and two listeners
on one port (`local-distinct-ports`), which names each container by its
name. The platforms run Go, TypeScript and Rust servers, jobs and
workers (D57, D65).

With `--watch`, `stack dev` applies each edit to the environment it runs
(#1256). It polls what the environment is built from, as `check --watch`
polls the schema tree (D72): that tree, and the directories outside the
output root the entrypoint modules reach, which the provisioner reads from
the manifests the build wrote (a `go.mod`'s `replace`, a `Cargo.toml`'s
`path`, a `package.json`'s dependencies). An edit to a schema is checked,
then generates the services it touched, their dependents and the stack; an
edit to an implementation generates nothing, unless the output root builds
from a mirror of it (D65), which the stack's build, or for a site its own,
brings up to date. The check resolves `[imports.<alias>]` as the build does,
so a stack that reaches a service of an import is followed like any other,
and a file of a `path` import is an edit. Whether the clients of two
services' imports fit beside each other is left to the build, which
generates those of the services the stack reaches, where the check covers
the whole schemas root. The stamps of the schema tree are
those of when the project began to open, before it read the naming file and
the configs, so a file saved between that and the end of the first build is
the first edit. The re-exports a check or a build adds to a service's
`src/index.ts` are no edit, and taking one out is. A service one of whose
sources changed while it was generated gets no build stamp: the next build,
of this watch or of a later command, generates it.
Then the provisioner reloads (`local.Provisioner.Reload`):

- It builds every server, worker, job and site, each tool's own cache
  making an unchanged one cheap, and plans every migration, before it
  stops anything. An error returns there, with the environment as it was.
- A migration with a destructive hazard is held: nothing of the edit is
  applied, and the command says to undo it or to start again, which applies
  it as every start does. The databases an engineer fills by hand are not
  lost to an edit that was saved half done. One with a data-dependent
  hazard is held too, when the table whose rows may fail the step has any;
  a start tries it, and fails when they do.
- A migration that fails restarts nothing. The plan it left in progress
  gives way to the next edit's when it changed nothing, or added all it adds
  and began to remove nothing, and the undone edit's plan, which has no
  step, ends one that changed nothing. A plan that stopped part way is
  finished before another to that schema runs: by the edit that made it,
  brought back, from the plan as it was written. It is not held then, since
  nothing but it can run. With that edit undone, the database's recorded
  model is the one the schema gives, and the environment runs on and takes
  every edit that leaves the schema alone, as a start does. The command says
  which it is.
- A built site is served from a copy of its build, under the program
  directory by its fingerprint, as a job runs a pinned binary: the next
  build writes over the package's output directory before the edit is
  known to apply. The copy of a held edit waits for the reload that
  applies it, and one nothing serves is removed.
- It restarts a process when its fingerprint changed: its command, its
  environment, and its binary's bytes or the files of the TypeScript
  packages it runs. So no table of which edit touches which process is
  kept, and an edit that generates the same code restarts nothing. For
  that, every build of one watch stamps the time of its first one on the
  files that carry a time, and that first build writes each service again,
  one whose build stamp matches too.
- A process that exits is reported and left down until the next edit; the
  rest of the environment runs on. Without `--watch` its exit ends the
  environment.

It applies to processes alone: an environment that runs as one, a binary,
a workerd bundle or the workerd runtime's, is refused.

Not built:

- Restarting a server or a worker that exits: `stack dev` stops the
  environment, or with `--watch` waits for the next edit.
- `--watch` over an environment that runs as one process.
- More than one process of a worker, whatever its `instances`.

The resolver is the same, so local and cloud differ only in their platforms
and connectors.

### 8.4 What the model needs from migrations

Migrations belong to `sqlgen`, for Postgres and SQLite, and D27 designs
them: `superschematic migrate plan` and the `superschematic-migrate` runner
(reference page "Schema migrations"). The stack model needs:

- an offline plan from the previously deployed schema to the new one. The
  baseline comes from the deploy manifest (section 11.2), so CI can show the
  SQL without a database;
- hazards on each step: destructive, rewriting or locking, or incompatible
  with the server version that is running. The deploy gate refuses a
  hazard the pull request has not acknowledged. A pull request commits
  its acknowledgments in the Stack service's
  `acknowledgments/<environment>.json`, each bound to the DB service, the
  hazard's id and the hash of the model the plan moves the service to,
  with why it is safe; the generated CI's plan and deploy jobs read it
  with `--acknowledgments`, and an acknowledgment of another move, or of a
  hazard the plan lacks, is refused (#636);
- an apply step a job can run: a Cloud Run job on GCP, the container
  locally;
- a check that a plan does not drop or retype a column that an `@source`
  view of a deployed API reads.

The apply step on GCP is built (D46). Each phase a deploy runs on a
database is one execution of the stack's Cloud Run job, `<stack>-migrate`,
through the target's `Migrations` seam:

1. The runner writes each plan with steps in the phase, and a job document
   that names them, into the state bucket, under
   `superschematic/migrations/<stack>/<run>/`. The document names the
   Cloud SQL instance, the database of each DB service on it, the plan and
   the IAM database users of the servers that connect.
2. It creates or updates the job to run the runner's image as the
   `migrator` account (section 7.3), with one task, no retry and an hour to
   finish, and runs it once with the document's `gs://` URL as its
   argument, `superschematic-migrate job --job <url>`. It waits for the
   execution, and a failed one fails the step with the execution's name,
   its logs' URL and the runner's error. Cloud Run says only that the
   container exited with an error, so the deploy reads what the task wrote
   to stderr from Cloud Logging, for up to 30 seconds while none has
   arrived, and reports the runner's error, the last line that begins
   `superschematic-migrate: `, else the first line, such as a panic's.
   With no line, or none it can read, it reports Cloud Run's message and
   says why. An error while waiting is not a failed execution: the step
   fails saying the execution may still be running, and the next deploy
   runs the phase again, which the runner resumes.
3. The job reads the document and the plans through Cloud Storage's API,
   and reaches each database through the Cloud SQL Go connector, with IAM
   database authentication as the migrator's IAM database user, so there
   is no password. The Cloud SQL platform gives each instance that user,
   with the `cloudsqlsuperuser` role, which owns the databases the
   platform creates, so the migrator creates the tables and owns them.

The job owns the database's privileges. After each phase's steps, it gives
every server that connects to the DB service, by its IAM database user,
USAGE on the schemas that hold the migrator's objects, SELECT, INSERT,
UPDATE and DELETE on its tables, SELECT on its views and USAGE and SELECT
on its sequences, leaving out the runner's state tables, and takes every
such privilege back from a user it gave them to that no longer connects,
all in one transaction. It takes nothing from a role the migrator is
granted: Cloud SQL gives `cloudsqlsuperuser` CREATE on the public schema
itself, and the first live deploy's job reported taking that back. The grant is table-level DML, not what each API
reads. The deploy manifest records the servers each DB service's job saw
connect, and a deploy runs the expand phase of a DB service whose servers
changed even when its plan has no steps, before the new server rolls out
and before a removed server's user goes. Since Postgres drops no role that
holds privileges, an IAM database user's node abandons the user when it
goes.

The runner's image is built once per release, with Cloud Build, from a
generated Dockerfile that installs the runner with `go install` from its
module at the release's tag, which the Go checksum database verifies,
onto distroless static. `runtime/migrate/go` carries no `replace`
directive, so `go install` takes it. The release is the one the binary is
part of; a binary built from a checkout names none, and
`SUPERSCHEMATIC_MIGRATE_IMAGE` names an image of the runner by digest in
its place, which `scripts/migrate-dev-image.sh` builds from the checkout.
A deploy with a phase to run readies the image before anything changes,
after the plans and the hazard gate (section 11.2): it finds the
release's image by its tag or builds it, checks that an image
`SUPERSCHEMATIC_MIGRATE_IMAGE` names in Artifact Registry exists, and
refuses a binary built from a checkout with no image named, saying what to
set, so a missing image no longer stops a deploy after its infrastructure
step. The target's runner does this as a `registry.MigrationPreparer`.
The local target runs the runner on the host (section 8.3).

### 8.5 Where the implementation lives

The unit of implementation is the API service, not the server. Each API
service has one implementation per language, at a conventional location,
found with no declaration:

- **Location.** The naming file's `[implementation_paths]` table holds a
  path template per language, from the repository root (the parent of the
  schemas root), in which the service name fills `{service}`. `go`
  defaults to `go/{service}`. A distribution changes the template, not
  each service.
- **Scaffold.** When the package is missing, superschematic writes it
  once: an `implementation.go` whose `New` builds `Implementations` with a
  struct per namespace, each method returning the API package's
  not-implemented error, which answers 501. For an API whose generated
  `Config` takes them, it also writes `AuthMiddleware(deps)`, which
  refuses every request with 401 until it verifies the end user, and
  `PayloadDecryptor(deps)`, which refuses every encrypted payload. For an
  API with a `@manualRouteRegistration` operation it writes
  `NewManualRoutes`, whose `ManualRoutes` holds a handler per such
  operation that answers 501 (D51). For an API with jobs it writes
  `NewJobs`, whose value has a method per job that returns the
  not-implemented error (D52), and for an API with workers `NewWorkers`,
  whose value has a method per worker that does (D53). It never writes
  into a directory that holds a Go file, so the package is the engineer's
  from then on: a stack's build fails on an API whose package declares no
  `NewManualRoutes` while the API declares a manual route, no `NewJobs`
  while it declares jobs, or no `NewWorkers` while it declares workers,
  an implementation that predates them, and says what to add. A stack's build scaffolds each API its servers
  serve; `build --scaffold` and `build-all --scaffold` scaffold each Go
  API built, outside a stack. A service the cache would restore builds
  again when its implementation is missing, and so does a stack that
  serves it, since the cache stores outputs, not the scaffold.
- **Module.** The entrypoint imports the package from the module of the
  nearest `go.mod` at the package or above it, up to the repository root,
  and reads that module's path on each build. When none holds a package
  the stack's build scaffolds, it writes a `go.mod` beside the scaffold,
  module `<go_module_root>/implementation/<service>`, which the engineer
  may rename. An existing package that no module holds fails the build.
- **Signature.** The API generator writes `Deps` and the constructor's
  signature in `deps.go`: `type Constructor func(deps Deps)
  (Implementations, error)`, which the scaffold asserts with `var _
  api.Constructor = New`. TypeScript and Rust get the equivalent with
  their entrypoints (section 8.6). `Deps` is typed and filled by the
  entrypoint:

  ```go
  type Deps struct {
      Config  EnvConfig              // the API's @envVars settings and derived fields (section 3.4)
      DB      orm.DatabaseInterface  // the ORM of its authDb, or of its one DB-kind dependency
      ShopApi *shopapisdk.ShopApiSDK // a Go SDK client per calls entry, with service credentials
      Logger  *zap.Logger
  }
  ```

  A field is left out when the API has nothing for it: `Config` without
  settings or edges, `DB` without a database. The logger is zap's, as the
  generated `Config`'s is, so the entrypoint passes one logger to both. A
  dependency must generate what `Deps` imports, its Go types (and so its
  ORM) for the database and its Go SDK for a callee, and the build refuses
  one whose config does not. `Deps` changes neither the generated
  `Config` nor `RegisterRoutes`.

  For an API with a `@manualRouteRegistration` operation, `routes.go`
  declares `ManualRoutes`, an `http.Handler` per such operation, named by
  its namespace and operation, and `Config.ManualRoutes`, and `deps.go`
  declares `ManualRoutesConstructor`, which the scaffold asserts with
  `var _ api.ManualRoutesConstructor = NewManualRoutes` (D51). The
  entrypoint passes the handlers `NewManualRoutes(deps)` builds as
  `Config.ManualRoutes`, and `RegisterRoutes` mounts each at its
  operation's route behind the middlewares the route would have as any
  other: the request log, the auth middleware of a route that needs a
  caller, the webhook verifier, the rate limit, the body limit, the
  service step, the permission check, the payload decryptor and the
  timeout. A nil handler answers 501. Without `Config.ManualRoutes`,
  outside a stack, `RegisterRoutes` mounts none, and the service mounts
  each route itself. The namespace's interface keeps a method for the
  operation, which a route mounted this way does not call:

  ```go
  type ManualRoutes struct {
      // OrderExportOrder answers GET /api/orders/{id}/export.
      OrderExportOrder http.Handler
  }

  type ManualRoutesConstructor func(deps Deps) (ManualRoutes, error)
  ```

  For an API with jobs, `deps.go` also declares `Jobs`, a method per job
  sorted by name, and `JobsConstructor`, which the scaffold asserts with
  `var _ api.JobsConstructor = NewJobs` (D52). A job is built from the
  same `Deps` as the API:

  ```go
  type Jobs interface {
      // ShipOrders runs the job ShipOrders, on */15 * * * * unless an
      // environment changes its schedule.
      ShipOrders(ctx context.Context) error
  }

  type JobsConstructor func(deps Deps) (Jobs, error)
  ```

  For an API with workers, it declares `Workers`, a method per worker
  sorted by name, which handles one message of the worker's queue, typed
  from its database's Go types, and `WorkersConstructor`, which the
  scaffold asserts with `var _ api.WorkersConstructor = NewWorkers`
  (D53):

  ```go
  type Workers interface {
      // FulfilOrders handles a message of the queue OrderPlaced, 4 at a time
      // unless an environment changes the worker's concurrency.
      FulfilOrders(ctx context.Context, msg shopdb.OrderPlaced) error
  }

  type WorkersConstructor func(deps Deps) (Workers, error)
  ```

Outside a stack the scaffold stays opt-in. Nothing imports the package
but a server's generated `main` (section 8.1), and a build of a tree whose
Go code lives elsewhere would gain a stub package beside it.

A server that serves several APIs calls each one's constructor with that
API's `Deps`, built from the server's shared connections and clients.

Not taken:

- A package path named on each server, such as `@server({ go:
  "example.com/acme/orders" })`. That is a string per server, and default
  servers would still need a convention.
- A `main` the engineer writes, calling a generated `Run(impl)`. That brings
  hand wiring back, and the server still has to name its main package.

### 8.6 TypeScript servers

A TypeScript server runs on Bun, which runs the generated packages' `.ts`
as they are, with no build step (D51). The pieces mirror Go's:

- **Derived config.** The API package's `config.ts` declares `EnvConfig`
  and `loadEnvConfig()`. `EnvConfig` extends the types package's
  `Loaded<Type>` of the `@envVars` settings with the fields of section 3.4
  under their names: a `Database` per sql edge, a `Service` per `calls`
  entry, and, unlike Go's, the API's callers field, a `ServiceAuthConfig`,
  when an operation has a service clause. `loadEnvConfig()` reads the
  settings with the types package's loader and the rest with the HTTP
  runtime's `loadDatabase`, `loadService` and `loadCallers`, which read the
  variables Go's `stackconfig` reads, and throws a `StackConfigError`
  naming every variable at fault. Vectors shared by both runtimes
  (`runtime/http/testdata/stackconfig_parity.json`) hold them to one
  encoding. A job and a worker are given no callers field, and an API
  with a callers field and a job or a worker gets
  `loadBackgroundEnvConfig()` too, which their entrypoints call: it reads
  what `loadEnvConfig()` reads but the callers field, which holds no
  issuers (D65).
- **Implementation.** `[implementation_paths] typescript` defaults to
  `typescript/{service}`. The API generator writes `Deps` and
  `Constructor`, `(deps: Deps) => Implementations |
  Promise<Implementations>`, in `deps.ts`, and, for an API with a route
  that needs an end user, `AuthenticatorFactory`, the type of the
  implementation's `authenticate`, which builds the router's
  `Authenticator` from `Deps` as Go's `AuthMiddleware(deps)` does. For an
  API with a `@manualRouteRegistration` operation it writes
  `ManualRoutes`, a `ManualRouteHandler` per such operation, and
  `ManualRoutesConstructor`, the type of the implementation's
  `createManualRoutes`, which builds them from `Deps` for the router's
  `manualRoutes` (D51). `Deps` holds `config`, `db`, a client per callee
  in a member named after it (`shopApi`), and `logger`, each left out by
  Go's rule. The scaffold writes the package once, as Go's does (section
  8.5), in a directory that holds no `.ts` file: `package.json`
  (`<npm_scope>/<service>-implementation`), `tsconfig.json`, and an
  `index.ts` whose `create` is a `Constructor` and whose methods throw the
  runtime's `notImplemented()`, with an `authenticate` that establishes no
  end user, a `createManualRoutes` whose handlers throw it too, and a
  verifier per `@hmacVerified` provider that refuses every request. An
  implementation that exists and exports no `createManualRoutes` while its
  API declares a manual route fails a stack's build, which says what to
  add, as one without its `createJobs` does (section 8.7). An
  implementation whose `package.json` lacks a package its scaffold would
  depend on now, such as the database's types after the API gains a
  worker, draws a warning from the stack's build that names the line to
  add; the build does not edit the file (D100). The types package
  re-exports superscalar's `parse<Scalar>Strict` and
  `normalize<Scalar>Strict` for each of its scalars, so the
  implementation makes a branded value without depending on superscalar
  (D25, amended). `deps.db` is a
  `pg` Pool that the runtime's `connectPostgres`
  (`@superschematic/http-runtime/postgres`) opens from the derived
  connection; a TypeScript ORM, when one exists, adds a typed client on
  the same pool. The Node Cloud SQL connector reads the instance's
  settings from the Admin API when the pool opens, where Go's dialer waits
  for the first dial; both pools connect to the database on first use.
  For a database whose DB service lists sqlite first, `deps.db` is a
  `SqlDatabase`, D1's interface, instead (section 18.6, D64).
- **Packages.** One Bun workspace spans the generated TypeScript packages,
  the servers and the implementations, so every import resolves with
  `workspace:*` or by name. Its root is the output root's `package.json`,
  which the generator owns, not the repository root's, which is the
  project's own: its members are `types/typescript/*`, `sdk/typescript/*`,
  `api/*` and `server/*/*`, and the implementations through a `../`
  pattern from the implementation template, which Bun 1.4 accepts, and
  the sites through their own. The naming file's `[implementation_paths]
  typescript_packages` lists further directories of the project's
  packages, a one-off job or a tool, which the root takes in the same way
  (#1045): such a package depends on a generated package with
  `workspace:*`, and the install links it, where a `file:` dependency
  from outside the workspace is a copy of the build before. No server,
  job or worker depends on one, so no image and no mirror holds one. The
  project's own packages, the
  implementations and the sites, are members of the default output root's
  workspace alone, `<schemas-root>/dist`, where every command writes
  without `--out`: an install links each member's `node_modules` into the
  root that installs it, so a second root that listed them would take
  their links over. Any other output root lists the mirrors of the
  implementations and the sites, `impl/*`, in their place (below). The
  default root holds only the packages of the services built into it, as
  a stack's build leaves it, and Bun refuses a whole install when one
  member's `workspace:` dependency is missing, so the root leaves out,
  with a `!` pattern, each implementation or site whose `workspace:`
  dependencies are neither on disk nor other members (D51, amended); once
  every service is built it leaves out nothing. Where
  `[paths]` names a checkout of superscalar, the HTTP runtime, the
  behaviors' core or the version-graph runtime, the root's `overrides`
  point every dependency on it at the checkout with a `file:` path from
  the root; a member's own `file:` path is read wrongly by Bun once
  members sit at different depths. The root depends on superscalar itself, which the runtime and
  the API packages import without naming. `bun install` runs in the output
  root, or in a generated package under it; an install inside an
  implementation does not find the root, and the lockfile lives in the
  output root. A site's `package.json` declares a second root, over the
  generated packages it imports, for an install in the site alone
  (#1050, section 8.10); in the output root's install the site is a
  member, where Bun reads neither its `workspaces` nor its `overrides`. A
  `file:` path or pattern climbs from the output root's physical path, the
  one Bun runs in, so an output root under a symbolic link, such as a
  temporary directory on macOS, resolves too.
- **Lockfile.** The install writes `bun.lock` beside the root, and the
  project commits it (D51, amended), so every install of one commit takes
  the same versions: the image's, the generated CI's and an engineer's.
  No build removes it, and the root it pairs with is the same bytes on
  every build of every service of the same schemas. The members'
  manifests are the build's and the implementations' are the project's,
  so nothing else is committed for it. The lockfile to commit is the one
  an install writes after `build-all`, so it names every package. A root
  that leaves packages out is a partial workspace: Bun would drop their
  packages from the lockfile, and a frozen install refuses it, so `stack
  dev` and a deploy install it with `--no-save`, which installs the
  versions the lockfile pins and leaves it as it is (D51, amended).
  Its `file:` paths, like the root's overrides, are relative to the output
  root, so it is the same on every machine with the same layout, and a
  change to the manifest of a checkout `[paths]` names changes it too. An
  output root is usually ignored whole (`dist/`), and git cannot take back
  a file under an ignored directory, so the rule ignores the output
  root's contents and takes the lockfile back:

  ```gitignore
  schemas/dist/*
  !schemas/dist/bun.lock
  ```

  Where a broader rule ignores the directory, such as a repository's
  `dist/`, the schemas root's `.gitignore` takes it back first (`!/dist/`,
  `/dist/*`, `!/dist/bun.lock`), as acme-shop's does. The ignore rules are
  the project's: the build of a stack with a TypeScript server, in a
  repository whose rules ignore the lockfile, prints one line naming the
  rule and the fix, and changes no ignore file. `stack init` (section
  11.1) writes the rule, and the take-back where a broader rule needs it.
- **Mirror.** A build of a stack into an output root other than the
  default one, as `stack dev --out` makes, copies each implementation its
  TypeScript servers, jobs and workers build against into
  `<output-root>/impl/<service>/`, as a Rust implementation's mirror is
  copied (below), and the root's workspace lists `impl/*` in place of the
  project's packages (D65, amended). The copy keeps its package's name,
  so a server's `package.json` names the implementation alike in every
  root and resolves to the root's own copy; Bun refuses two members of
  one name, so the default root, whose servers build against the
  project's packages, its members, holds no copy. So another root's
  install leaves the project's `node_modules` as the default root's
  install linked them, two output roots build and install at once, and the
  image of a server in another root needs no implementation directory.
  The copy's `package.json` is the package's, its members in their order,
  with a first member `"//"` that says it is a copy a build writes, by
  which a build knows the directory as its own, and each dependency on a
  path (`file:`, `link:`, `./` or `../`) re-based for the copy's
  directory: one into the default output root names the same place under
  the current one, one inside the package stays, since the copy holds it,
  and any other names the same directory. A dependency by name or with
  `workspace:` needs none. The copy holds the package's other files by
  the walk a Rust mirror's are chosen by: not `.git`, a `node_modules`
  directory at any depth, which the root's install links anew, the root's
  `bun.lock` or `bun.lockb`, or what the package's `.gitignore` files
  leave out. A TypeScript package has no build directory its toolchain
  fixes, as Cargo's `target/`, so its `.gitignore` files say what its
  build writes. A build writes only the files whose content changed,
  removes the files the package no longer has, and removes a copy no
  server, job or worker package under the output root depends on, and,
  in the default root, every copy. A change to the package reaches another
  root's servers with that root's next build of the stack, which `stack
  dev` runs first. A site's build into another root copies its package
  the same way, to `<output-root>/impl/<site>/`, with a notice that names
  it a site and without the package's `workspaces` and `overrides`, which
  name the default output root's packages (#1050), and a build of a stack
  there keeps the copy of each site the project has a package for (D65,
  amended). Wherever a site builds, `stack dev`, a deploy or `stack
  build`, it builds in the copy when the output
  root's workspace lists `impl/*`, after that root's install, against the
  root's own SDKs, and in its own package otherwise; a root that lists the
  copies and holds none of the site stops the build. A `build-all --cache`
  into another root builds each site every time, since its inputs do not
  cover the copy.
- **Entrypoint.** The `server` generator writes
  `<output-root>/server/<stack>/<server>/` for a TypeScript server in the
  pass that writes the Go ones (section 8.1): `package.json`
  (`<npm_scope>/<stack>-<server>-server`, a workspace member that depends
  with `workspace:*` on each served API package, each implementation by
  the name its `package.json` gives it, each callee's SDK and the types
  package of each database an identity store reads, and on the runtime,
  Hono and, with a database, `pg`), `tsconfig.json` and
  `main.ts`. `main.ts` does what Go's `main` does:
  - starts trace export, which the environment turns on
    (`startTelemetry`, section 8.11), reads `$PORT`, 8080 when unset, and
    logs JSON lines through the HTTP runtime's `createLogger`, bound to
    the stack and the server;
  - loads each API's config with `loadEnvConfig()`, and opens one pool per
    database with `connectPostgres`, shared by every API on it. Only a
    server some environment places on Cloud SQL depends on the Cloud SQL
    Node connector; any other refuses a Cloud SQL configuration at
    startup and says to build the stack again, as Go's does. A database
    whose DB service lists sqlite first is the SQLite file its `sqlite:`
    URL names, opened with `openSqlite` (section 18.6), and the package
    then depends on no `pg` for it;
  - builds one SDK client per API called, with the endpoint's URL and
    `serviceCredentialFor` its credential, and calls each implementation's
    `create(deps)`, and its `authenticate(deps)` where a route needs an end
    user. An API whose server authenticates with the identity runtime
    (D50) has no `authenticate`: `main.ts` builds one identity store per
    database such an API reads, `postgresIdentityStore` over its pool and
    the `identityDescriptor` the database's TypeScript types export, and
    the API's service with its generated `identityService()`, from the
    config `identityConfig` reads from the API's identity config field
    with `parseIdentityConfigJSON`, the runtime's defaults when unset; a
    refused config stops the server. The router takes it as `identity`.
    The end user travels per call, `{ forward: ctx }` (D37), so no handler
    captures it as Go's `CaptureAuthorization` does;
  - mounts each API's `buildRouter` on one Hono app, with
    `authenticateService: serviceAuthenticator(config.<API>_CALLERS)` for
    an API with a service clause, and `manualRoutes`, the handlers the
    implementation's `createManualRoutes(deps)` builds, for an API with a
    `@manualRouteRegistration` operation, which the router mounts behind
    the operation's route controls and auth gate (D51), then the
    runtime's `notFoundHandler` and `errorHandler`. A Go server mounts
    such an operation too, with the handler its implementation's
    `NewManualRoutes(deps)` builds (sections 8.1 and 8.5), and so does a
    Rust server, with the handlers its implementation's
    `create_manual_routes(deps)` builds (below). Hono merges
    the routers' routes, so an identity API's
    router registers its CORS on each of its own routes: a request gets
    the CORS of the API that serves it alone, and a preflight that of the
    API that registers the method it asks for, as Go's dispatch does.
    The build refuses two served APIs that register one method and path,
    a manually routed operation included, which every server's router
    mounts;
  - serves `/healthz`, and `/readyz`, which answers 503 `draining` during
    shutdown and 503 `unavailable` with each database whose ping fails
    within two seconds, through `Bun.serve`, which it hands Hono as the
    routes' bindings, so the runtime reads the peer's address from it;
  - closes a connection that was idle for 10 seconds, Bun's default, which
    it sets as `Bun.serve`'s `idleTimeout`, and states the same constant in
    the `Keep-Alive: timeout=10` header of each response;
  - on SIGTERM or SIGINT stops taking requests, gives those in flight ten
    seconds, ends the pools and exits; a second signal exits at once.

  Bun runs `main.ts` as it is. A mismatch between the implementation and
  `Deps` shows when `tsc` checks the package, as the generated CI's
  `check` does (section 11.3), not when Bun runs it.
- **Jobs and workers.** Each job (section 8.7) and worker (section 8.8)
  of a TypeScript API gets a package of its own beside the servers', at
  `<output-root>/server/<stack>/<job>/`, with the server's
  `package.json`, `tsconfig.json`, Dockerfile and ignore file. Its
  `main.ts` takes the wiring the server's shares, `wiring.ts.tmpl`: the
  API's config, a pool per database, a client per API called, a handle
  per bucket and the `Deps` literal, as the server builds them. It builds
  no identity service, reads no callers or CORS field, and listens on no
  port, so its Dockerfile sets no `PORT` and exposes nothing. SIGTERM or
  SIGINT aborts the signal it hands the job or the worker loop; a second
  signal exits at once, as a server's does. It ends its pools before it
  exits. The generated CI's `check` type-checks its package as it does a
  server's (section 11.3).
- **Image.** With the naming file's `[paths]` naming the checkouts of
  superscalar's TypeScript binding and the HTTP runtime's package, which
  no registry serves yet, the Dockerfile's addon stage builds
  superscalar's Node addon with `cargo build -p superscalar-napi` for the
  image's platform, on `rust` at the release `tools.env` pins, against the
  glibc of the Debian release the Bun image runs on. The build stage, on
  `oven/bun` at `tools.env`'s Bun release, puts the addon in the binding's
  `native/`, builds the binding's and the runtime's `dist/`, which the
  root's overrides copy, and installs the workspace without development
  packages, frozen to the committed lockfile, which fails when the
  lockfile no longer matches the packages the build wrote. A context
  without the lockfile, as in a project that has not committed it,
  resolves afresh and prints that it does, so two images of one commit
  may differ. The image keeps that fallback rather than refusing: the
  generated CI's `check` refuses a missing or stale lockfile, and every
  deploy job waits for it (section 11.3). The image copies the output root and the
  implementations it runs from that stage and runs `bun main.ts` as the
  non-root `bun` user, with `PORT=8080`. `Dockerfile.dockerignore` takes
  in the workspace's root and lockfile, every member's manifest by
  pattern, so the context does not depend on which services built before
  the stack, every types package, each package the server depends on
  whole, the two checkouts without their build output, and the
  superscalar crates. In an output root other than the default one, the
  implementations are the root's copies under `impl/`: the context takes
  their manifests by pattern and the server's own whole, and no
  implementation's own directory. Without either `[paths]` key no Dockerfile is
  written, and the build says why. The deploy builds it as it builds Go's,
  from the Dockerfile at the server's path.

`stack dev` runs a TypeScript server on Bun beside the Go servers (section
8.3). acme-shop's storefront is the proof: its implementation is the
workspace package `typescript/shop-storefront`, whose `create` keeps carts
in memory and whose `authenticate` knows its callers by static tokens,
built from `Deps`; `shop-stack` deploys and exposes it; and
`TestStackDevRunsTheShop` waits for its `/readyz` and reads a cart through
its API, then runs it once more in an output root of its own, against that
root's copy of the package, and sees the example's packages keep the links
the default root's install made. The example's other TypeScript, its
clients and type tests, is a second member, `typescript/clients`, so
nothing in the example links a package by hand.
`TestTypeScriptServersBuildInAnyOutputRoot` builds a fixture into two
other output roots, in turn and at once, installs each frozen to its
lockfile and runs a server there against its own copies, and fails without
the mirror on the project's links.

#### Rust servers

A Rust server is the TypeScript server's twin on tokio (D57). A server is
Rust when the APIs it serves are, by `outputs.api.language` `RUST`, and so
are the jobs and workers of a Rust API (D65; sections 8.7 and 8.8).

- **Derived config.** The API crate's `config.rs` declares `EnvConfig`
  and `load_env_config()`: the `@envVars` settings beside a `Database` per
  sql edge, a `Service` per `calls` entry, a `Bucket` per `buckets` entry
  (D54), the callers field, the CORS
  field and, over the user model, the identity config, which the HTTP
  runtime's `stackconfig` readers and `identity::Config::parse` read from
  the variables Go's `stackconfig` reads. Its error names every variable
  missing or invalid. A job and a worker are given no callers field, and
  an API with a callers field and a job or a worker gets
  `load_background_env_config()` too, which their entrypoints call: it
  reads what `load_env_config()` reads but the callers field, which holds
  no issuers. The identity config and CORS fields read as their defaults
  when unset, so neither needs one.
- **Implementation.** `[implementation_paths] rust` defaults to
  `rust/{service}`. The API crate's `deps.rs` declares `Deps` (`config`,
  `db`, a Postgres pool from the runtime's `postgres`, a client per callee
  from its Rust SDK, an `Arc<dyn Bucket>` per bucket, the runtime's
  provider-neutral `bucket::Bucket` (section 8.9), and `span`, the API's
  `tracing` span) and `Handlers`,
  which the implementation's `create(deps)` returns; the entrypoint joins
  them with what it builds through `Implementations::new`. For an API with
  a `@manualRouteRegistration` operation, the crate's `ManualRoutes` trait
  has a handler per such operation, which takes the route's
  `RequestContext` and axum's `Request` and answers a `Response` or an
  `ApiError`, and `build_router_with_manual_routes` mounts them behind the
  request id, the webhook verifier and the controls the route would have
  as a mounted one; the implementation's `create_manual_routes(deps)`
  builds them, and the scaffold's answer 501 (D51). An implementation that
  exists and declares no `create_manual_routes` while its API declares a
  manual route fails a stack's build, which says what to add. The scaffold
  writes the crate once, in a directory that holds no `Cargo.toml`, as
  its own workspace, so no `Cargo.toml` above it claims it. The server's
  crate depends on its mirror by the package name its `Cargo.toml` gives
  it.
- **Mirror.** The crate names the API crate by its path under the output
  root its scaffold was written for, which its editor and its own `cargo
  test` build against. So each build of a stack copies each
  implementation its Rust servers build against into
  `<output-root>/impl/<service>/`, and the server crates depend on the
  copy (D65): an output root builds against its own API crates alone,
  `stack dev --out` builds anywhere, and two output roots build at once.
  The copy's `Cargo.toml` is the crate's with every path dependency
  re-based for the copy's directory: the API crate's names the current
  output root's `api/<service>`, any other under the output root the
  crate names its API crate under names the same place under the current
  one, and the crate's `[workspace]` table and `package.workspace` go. A
  crate that inherits a field or a dependency from a workspace
  (`workspace = true`), or whose build script or targets lie outside it,
  is refused. The copy holds the crate's other files as a package of it
  would: not the root's `Cargo.lock` and `target/`, `.git`, or a
  directory with a `Cargo.toml` of its own, nor what `[package] include`
  leaves out when it is set, or else what `[package] exclude` and the
  crate's `.gitignore` files leave out, so it holds what a fresh checkout
  builds from. A build writes only the files whose content changed, so
  Cargo's fingerprints keep a rebuild cheap, removes the files the crate
  no longer has, and removes a mirror no server, job or worker crate
  depends on. A change
  to the crate reaches the servers with the next build of the stack, which
  `stack dev` runs first; a source that includes a file outside its crate
  by a relative path does not build from the copy.
- **Workspace.** `<output-root>/Cargo.toml` is a virtual workspace whose
  members are the crates of the Rust servers, jobs and workers of every
  stack built into the output root, `server/<stack>/<deployable>`, listed
  by name since `server/*/*` holds
  the Go and TypeScript servers too, and Cargo refuses a member without a
  `Cargo.toml`. It excludes `api`, `engine`, `sdk` and `types`, so a
  generated crate under the output root builds on its own, as before, and `impl`, so a mirror is no
  member, whose dev-dependencies Cargo would resolve. The generated crates
  the servers depend on and the implementations' mirrors are path
  dependencies, not members, and its lockfile, `<output-root>/Cargo.lock`,
  pins every crate they reach, and names no path crate's directory, so it
  holds in any output root. The lockfile lies outside
  `server/<stack>`, which each build empties, and the project commits it
  as it commits `bun.lock` (D51, amended): `dist/*` and `!dist/Cargo.lock`
  take it back from an ignored output root, and the build says so in one
  line when git ignores it. Each build of a stack with a Rust crate brings
  it up to date with `cargo update --workspace`, which writes it when there
  is none, adds what a manifest gained, drops what none needs, and changes
  no version it pinned of a crate still needed. A build without cargo on
  PATH, or one cargo cannot resolve, as a build of the stack alone before
  its services, leaves it as it is and says so in one line. The crate's
  package is `<rust_crate_prefix><stack>-<server>-server`, unique in the
  workspace whichever stacks share a server's name, and its one binary is
  the server's name; a job's is `...-<job>-job` and a worker's
  `...-<worker>-worker`, each with a binary named after the deployable.
- **Entrypoint.** `src/main.rs`, on a tokio runtime:
  - installs the runtime's JSON-line log, with the stack and the server on
    every line, and trace export beside it when the environment names a
    collector (`telemetry::start`, section 8.11);
  - loads each API's `EnvConfig`, and stops naming the API and each
    variable when one fails;
  - opens one pool per database, shared by every API on it
    (`postgres::connect`), which connects when first used: to a URL, or to
    a Cloud SQL instance over the socket Cloud Run mounts, as the IAM
    database user, so a Rust server needs no Cloud SQL connector;
  - builds one SDK client per API called, shared by every API that calls
    it, with the token source its credential names
    (`stackconfig::credential_source`) and its header names; the end user
    travels per call, `RequestOptions::forward`;
  - opens one bucket per Bucket service, shared by every API that lists
    it, with the runtime's `bucket::open`, which makes no request: on
    GCS as the workload's account, or on the emulator its connection
    names (section 8.9), or on S3, Azure or a local directory when the
    connection's `<field>_PROVIDER` names one (#1088). The crate turns on
    the runtime's `gcs` feature only when one of its APIs lists a bucket,
    and forwards `bucket-s3`, `bucket-azure`, `bucket-local` and
    `bucket-all` as features of its own, off by default;
  - calls each implementation's `create` with its `Deps`, then builds, for
    an API over the user model, one identity store per database
    (`identity::store` over `PostgresPool`) and the API's identity service
    from its identity config field, and, for an API with a service clause,
    a `JwtServiceAuthenticator` over its callers field, which it joins with
    the handlers through `Implementations::new`. An API with webhooks has
    its verifiers checked first, where `build_router` would panic. An API
    with a `@manualRouteRegistration` operation has its handlers built by
    the implementation's `create_manual_routes`, from a clone of its
    `Deps`, and its router built with `build_router_with_manual_routes`;
  - serves `/healthz`, and `/readyz`, which answers 503 `draining` during
    shutdown and 503 `unavailable` with each database whose ping fails
    within two seconds, and hands every other request to the router of
    the API whose operations take its method and path, a preflight by the
    method it asks for, and the routes every router registers, its OpenAPI
    document and docs, to the first, as Go's dispatch does. The site CORS
    of the APIs a site calls (`cors::SiteCorsLayer`, from each one's CORS
    field) is outermost, and each identity API's router answers its
    trusted origins inside it;
  - listens on `$PORT`, 8080 when unset, with each peer's address for the
    rate limits, and on SIGTERM or SIGINT answers `/readyz` 503, stops
    taking connections and gives those in flight ten seconds; a second
    signal exits at once.
- **Image.** The Dockerfile's build stage, on `rust` at the release
  `tools.env` pins, builds the crate in the workspace with `cargo build
  --release --locked`, which fails on a lockfile that does not match the
  crates, and fails first, saying to build and commit it, when the context
  holds none. A deploy's context gives every file one time, and Cargo
  takes a path crate whose files are no newer than its last build as
  built, so the stage touches the context's files before it builds: the
  target cache every Rust image's build shares keeps the registry's crates
  compiled, and the rest is compiled from the context. The image runs the
  binary on distroless `cc`, which holds the glibc and libgcc it links (its
  TLS is rustls, which links no OpenSSL), as the non-root user, with
  `PORT=8080` for a server and no port for a job or a worker. Cargo reads every member and every crate a member
  reaches by path to check the lockfile, so `Dockerfile.dockerignore`
  takes in, by pattern, every member's manifest and sources, every Rust API
  crate's manifest, sources and `openapi.json`, the Rust SDKs and types,
  and every implementation's mirror under `impl/` whole, then the
  checkouts of the HTTP runtime, the schema runtime and superscalar's
  crate with its workspace's root manifest, whose lints the crate
  inherits, and the version graph's Rust engine where the naming file
  names it. No implementation's own directory goes in.
  Without `[paths] scalar_rust` or `schema_runtime_rust`, or with a
  checkout outside the build context, no Dockerfile is written, and the
  build says why.
- **Local.** `stack dev` builds each Rust server's, job's and worker's
  crate with `cargo build --release --locked` into the program directory's
  Cargo target directory and runs its binary (section 8.3). Its build of the stack has
  brought the mirrors and the lockfile up to date first, so a change the
  engineer makes to an implementation, its manifest too, reaches the
  servers and the lockfile through `stack dev`, with `--out` anywhere.
- **CI.** The generated `check` sets up the Rust release before the build,
  refuses a lockfile git does not track or the build changed, and runs
  `cargo check --locked` in each Rust server's, job's and worker's crate
  (section 11.3).

`TestStackDevRunsARustServer` runs a Rust server over Postgres that calls
another and opens its bucket on the emulator, and signs an end user in
with the identity runtime. `TestStackDevRunsRustJobsAndWorkers` runs a
Rust API's server and worker, and its job through `stack run` (sections
8.7 and 8.8): the job puts an object per product in the API's bucket on
the emulator, the worker reads each and deletes those it handles, and the
server lists what is left and signs a URL that downloads it (section
8.9).
acme-shop's `TestStackDevRunsTheShop` runs `shop-stock`, a Rust server
over `shop-db`'s table `Inventory`, which implements Stock (D70, D103),
whose sales admit only
`shop-orders`, which tells it what a placed checkout sold through
`shop-stock`'s Go SDK with its edge's credential. A sale that leaves a
product low enqueues `StockLow` in one transaction; `shop-stock`'s Rust
worker `ReorderStock` files the product's restock request, and its Rust
job `OrderRestocks`, which the test runs with `stack run`, orders it
(D65).

Trace export is section 8.11's (D67).

#### Apps (D78)

An app is the project's own HTTP program over a Rust API: its routes are
the project's, and it runs beside the API's servers as a deployable of
its own. It is declared on an empty class of the API, as a job is:

```ts
import { app } from "@superschematic/api";

// The back office staff run the warehouse from.
@app({ extensions: ["topcoat"] })
export abstract class Backoffice {}
```

- **The program.** A library crate the project writes at the naming
  file's `[implementation_paths] rust_app`, `apps/{app}` by default,
  which exports `pub async fn serve(parts: <api crate>::apps::<App>Parts)
  -> std::io::Result<()>`. The parts hold the API's `deps`, its
  `implementations` and
  `addr`, every interface at `PORT` (8080 when unset). `serve` binds
  `parts.addr` and serves until the process should exit. The build
  scaffolds a missing crate once, whose `serve` answers every request
  with 501 Not Implemented.
- **The entrypoint.** `server/<stack>/<app>/`: its `main` builds `Deps`
  and the implementations as the server's wiring does, and calls `serve`.
  The Dockerfile is the server's, and its context also takes
  every crate the app's crate reaches by path.
- **The deployable.** `<api>-<app>` in kebab case, on a Rust API; a Go
  or TypeScript API's app is refused until they follow. Its edges, its
  config, its callers field and its identity are its API's. `expose`
  names it beside its API's handle, `{ of: ShopStock, app: "Backoffice"
  }`, and an element takes `{ of, app, enabled }` with the platform's
  settings. An app turned off runs nothing and needs no image.
- **Calling its own API.** `@app({ callsApi: true })` gives the app an
  http edge to its API's server (#1394): the address and credential of the
  edge reach `serve` as the parts' `api`, and the API's callers field
  lists the app, which serves the API. Without it the app has its
  implementations in process and no way to the server.
- **Extensions.** `extensions` names what the app's build needs. A
  binary that does not link one resolves, plans and inits the stack, and
  refuses every command that builds it: `build-all`, `stack dev`, `stack
  build`, and `stack deploy` and `stack prepare` unless `--no-build`.
- **Readiness.** `readiness` names a path the program answers with 200
  once it is ready to take traffic, and with another status, 503 say,
  until then: `@app({ readiness: "/readyz" })`. It is an absolute path
  with no query, no fragment and no space. The program owns every route
  and the entrypoint serves none beside it, so the path is the program's
  to answer, and what it checks, its pools, its caches, a warm-up, is
  the program's to say. Without it, an app is ready once its port
  accepts a TCP connection, which passes as soon as the program listens,
  whatever its pools reach (#654).
- **Targets.** `local` runs a process with a port, ready once a GET of
  its readiness path answers 200, as a server's `/readyz` does, or,
  with none, once it accepts a TCP connection. A Rust app whose crate
  reaches `topcoat` in its Cargo.lock gets the asset bundle its image
  carries when the Topcoat CLI is on PATH: `stack dev` runs `topcoat
  asset bundle --release --bin <binary>` over the environment's Cargo
  target directory into `apps/<app>/assets` under the environment's
  directory, and runs a copy of the binary beside it, since every Rust
  deployable shares the target directory's `release/assets`. Without
  the CLI, or under a Cranelift build or one with features, which the
  CLI's own build would not reproduce, it says so and runs the app with
  no bundle (#654). gcp runs a Cloud Run
  service, `gcp.cloudrunapp`, whose startup probe is a GET of the
  readiness path on the server's `/readyz` schedule, or, with none, a
  TCP connection. It has no liveness probe: Cloud Run's liveness probes
  are HTTP or gRPC, never TCP, an app declares no path for one, and the
  readiness path may answer 503 while a database is down, which is no
  reason to restart the instance. An app not exposed is
  internal-only and reachable by no one. cloudflare runs it in a
  container, `cloudflare.container-app`, whose version binds the
  readiness path as `CONTAINER_READINESS`; its proxy forwards no request
  until a GET of that path answers 200, or, with none, until `/healthz`
  answers below 500, which any program listening on the port does.
  kubernetes runs a Deployment behind a Service, `kubernetes.app`, whose
  startup and readiness probes GET the readiness path, or, with none,
  connect to its port, and whose liveness probe is a TCP connection
  either way (section 21.2).

### 8.7 Jobs

A job is a run to completion that an API service declares, with `@job` on
a class of its schema (D52):

```ts
// The warehouse's pick run: it ships every order FulfilOrders fulfilled.
@job({ schedule: "*/15 * * * *", timeZone: "UTC", timeout: "5m", retries: 1 })
export abstract class ShipOrders {}
```

- **Declaration.** `@job` comes from `@superschematic/api` and goes on a
  class of an API schema that holds no fields and extends nothing. Every
  argument is optional: `schedule`, a five-field cron (minute, hour, day of
  the month, month, day of the week; no descriptor such as `@hourly`, and
  no time zone prefix); `timeZone`, an IANA name, UTC unless set;
  `timeout`, a duration of whole seconds as Go writes one (`90s`, `10m`,
  `1h30m`), ten minutes unless set, Cloud Run's default for a task; and
  `retries`, zero or more, none unless set. The class is no type: the IR
  records it in `Schema.Jobs` (`ir.Job`), with its name and comment, and
  the data forms write it under `jobs:`. No type, operation set or other
  job of the schema takes its name, nor another job its Go method.
- **Code.** The API's implementation package implements it, with the same
  `Deps` as the API: the API generator writes a `Jobs` interface, a method
  per job taking a context and returning an error, and the scaffold writes
  `NewJobs` with a method that returns the not-implemented error (section
  8.5). A TypeScript API's `deps.ts` declares `Jobs`, a method per job in
  camel case, `shipOrders(signal: AbortSignal): Promise<void>`, and
  `JobsConstructor`, `(deps: Deps) => Jobs | Promise<Jobs>`; the scaffold
  exports `createJobs` with a method that throws the runtime's
  `notImplemented()`. The signal is Go's context: SIGTERM aborts it.
- **Deployable.** Each job of an API in the stack is a deployable of kind
  `job`, named after its API service and its class in kebab case
  (`shop-orders-ship-orders`, `ir.JobDeployableName`). Not after the
  server that serves the API: grouping APIs into an `@server` leaves a
  job's name, and every cloud resource named after it, as they were, and
  two APIs of one server may each declare a job of one name. No class
  declares a job's deployable, so a name another deployable takes is
  refused. The name is lower case, digits and hyphens, as a Cloud Run
  job's and a service account's are; a target refuses one longer than its
  resources take, as it does a server's.
- **Edges and config.** A job's edges are its API's (section 3.3), so it
  connects to the same database and calls the same services, through the
  connectors from its platform, which a target registers beside its
  server's. Its config fields are its API's `@envVars` fields and the
  fields its edges derive, and it takes the `env` its API's server is
  given, under its own; a key the server takes for another API it serves
  does not reach it. It reads the API's secrets, and has no callers field
  and no identity config field, since it serves no request: its entrypoint
  builds no identity service (D50), and its `Deps` reach the user model's
  tables through the ORM. It rolls out after its callees, as a server
  does (section 5.3).
- **Identity.** A job serves its API in a callee's callers field. A
  callee's `from: [ShopOrders]` therefore admits ShopOrders' server and
  its jobs alike, and `Caller.Deployable` tells them apart. Resolution's
  check that each edge reaches an operation its caller may invoke (section
  9.3) covers the API's calls through its server; a job takes the edges
  whether or not it makes the calls, so its own are not checked. It
  forwards no end user, so it reaches what admits its API's identity or
  anyone.
- **Entrypoint.** The `server` generator writes a Go module per job at
  `<output-root>/server/<stack>/<job>/`, beside the servers' and from the
  same templates, so the build's pass that removes what it no longer
  writes covers it: `main.go`, `go.mod`, `cloudsql.go` where some
  environment places the API's database on Cloud SQL, and a Dockerfile
  with its ignore file. `main` builds `Deps` as a server's does (section
  8.1): the API's `EnvConfig`, a pool per database and a client per API
  called, which sends the job's service credential and forwards no end
  user. It calls the implementation's `NewJobs`, then the job's method
  once, with a context SIGTERM and SIGINT cancel. It logs `job started`,
  then `job done` or `job failed` with how long the run took, through
  zap, and exits 1 when the method returns an error, so the platform
  records the run as failed and runs it again if its retries allow. It
  serves no port and answers no health check. A package that predates its
  jobs, with no `NewJobs`, fails the build with the signature to add
  (section 8.5). A TypeScript job's package (section 8.6) does the same on
  Bun: `main.ts` loads the API's `EnvConfig` with
  `loadBackgroundEnvConfig()` where it has a callers field, which no job
  is given, calls the implementation's `createJobs`, then the job's
  method once with the signal, logs `job started`, then `job done` or
  `job failed` with how long the run took in seconds, through the HTTP
  runtime's logger, and exits 1 when the method rejects. An
  implementation that exists and exports no `createJobs` fails the build
  with what to add; the build reads the exports from its source, a
  declaration, an export list or a re-export of a whole module, which
  may export it. A Rust job's crate (section 8.6, D65),
  `<rust_crate_prefix><stack>-<job>-job`, a member of the output root's
  Cargo workspace, does the same on tokio: `main.rs` loads the API's
  `EnvConfig` with `load_background_env_config()` where it has a callers
  field, which no job is given, calls the implementation's `create_jobs`,
  then the job's method once with the HTTP runtime's
  `Shutdown::on_signals()`, logs `job started`, then `job done` or `job
  failed` with how long the run took in seconds, through the runtime's
  `logging`, its lines naming the job as `job`, and exits 1 on any
  failure. `Shutdown` logs `shutting down` on the first signal, a line
  the Go and TypeScript jobs do not write, and a second ends the run at
  once. An
  implementation whose `src/lib.rs` declares no `create_jobs` fails the
  build with what to add.
- **Image.** A job's Dockerfile is a server's (section 8.2), with the
  binary at `/job`, and a Rust job's at `/<job>`, with no port. `stack
  build` builds it, `--image` and the deploy manifest pin it, and the
  deploy rolls it out, as they do a server's (section 11.2); the target's
  `ImageBuilder` takes the job's name in `BuildRequest.Deployable`.
- **Schedule.** The decorator's schedule, a five-field cron in its time
  zone (UTC unless set), is the default. An environment's settings change
  it or turn it off: `{ of: ShopOrders, job: "ShipOrders", schedule,
  timeZone, enabled }` (section 4.1). A member of a parameterized
  environment runs no schedule unless its settings turn one on, with
  `enabled: true`. A job with no schedule runs only on demand, and turning
  on a schedule a job does not have is refused. Resolution records what
  runs on the job's deployable (`ir.ResolvedJob`): its API and class, the
  schedule it runs on in the environment, empty for none, the time zone,
  the timeout in seconds, the retries, and whether it runs on every
  deploy.
- **On every deploy.** `{ of: ShopOrders, job: "BackfillTotals",
  onDeploy: true }` runs a job once on every deploy of the environment
  (D52, amended), whether or not it has a schedule: a backfill that fills
  what the new version's servers write, a cache to warm, reference rows
  to bring up to date. Resolution puts each such job in a jobs step of
  the deploy order (section 5.3) after the last rollout wave, so every
  server of the new version runs, and before the contract phase, so the
  job may still read what the contract drops, and the contract's
  tightenings, a column made `NOT NULL` among them, hold only after it.
  The deploy runs each job through the target's `JobRunner`, as `stack
  run` does, with the image, or the bundle, the rollout gave it, waits for
  the run, its retries included, and fails at the jobs step when its last try fails,
  with that try's error: the contract does not run, the manifest records
  the failure and the model between the phases, as for a failed rollout
  (section 11.2), and the next deploy runs the job again. Every deploy
  runs it, a deploy that changes nothing included, so it must be
  idempotent. The setting merges over the `extends` chain as any setting
  does, so a member of a parameterized environment inherits it, unlike a
  schedule, and `onDeploy: false` turns it off; a server's or a worker's
  `onDeploy` is refused. A target with no `JobRunner` has its deploy
  refused before any step. A job whose artifact is a bundle (D64) runs
  with the bundle the rollout pinned, through its Workflow on cloudflare
  (section 18.9, D64, amended).
  `stack plan` lists the jobs a deploy runs. `stack dev` runs each one
  once the environment is up, after the last rollout wave, waits for it,
  logs its end, and, as with every run of a job, a failure never stops
  the environment; a run of it from `stack run` makes it skip that run.
- **Running locally.** The local target lowers a job to a
  `local:process/job:Job` node, and `stack dev` builds its binary in its
  rollout wave, as it builds a server's, or, for a TypeScript job, installs
  the output root's workspace and runs `bun main.ts` in its package with
  nothing to build, or, for a Rust job, builds its crate with cargo into
  the target directory the environment's Rust servers share (D65), then
  runs each schedule beside
  the servers until Ctrl-C (section 8.3): never two runs of one job at
  once, a run that comes due while the last goes on skipped, each line of
  its output with the job's name in front, a run stopped at the job's
  timeout, SIGTERM first, and run again up to its retries when it fails. A
  run's end is logged, success or failure, and never stops the
  environment.
- **On demand.** `superschematic stack run <environment> <job>` runs a job
  once, waits for it, and exits non-zero when its last try fails. On the
  local target it runs against the environment `stack dev` runs, from
  another terminal: it builds no schema, reads the environment the last
  build resolved and the program `stack dev` rendered, so the run has the
  environment's values, secrets and keys, and builds the job's binary
  again, so a change to the job's implementation is in the run. It refuses
  an environment whose container or servers do not answer. A lock file per
  job in the environment's state directory keeps its runs apart: the
  schedule skips a run while `stack run`'s goes on, and `stack run` refuses
  to start while the schedule's does. On a cloud target it runs the
  deployed job, with the image or the bundle the deploy manifest records,
  through the target's `Jobs` seam (section 11.1), and refuses a target
  without one and a run whose last deploy did not roll the job out.
- **gcp.** The job platform is `gcp.cloudrunjob` (section 7.2), with
  connectors from it to Cloud SQL and to Cloud Run that share the server's
  `Connect`.
  - A job is a Cloud Run job named after the deployable, as a server's
    service is, with a service account of its own by the same name, the
    API's secrets, Cloud SQL volume and config, and Direct VPC egress when
    its API calls another. It has one task, the decorator's timeout for
    each try and its retries, which Cloud Run caps at 10, so a job with
    more fails to lower; its settings are the task's `cpu` and `memory`.
    The deploy pins its image as a server's. Its account's id is its name,
    which GCP holds to 30 characters, the value of each parameter
    included: `shop-orders-ship-orders-pr` leaves four for a pull
    request's number.
  - An enabled schedule is a Cloud Scheduler job, named as the job is,
    that POSTs to the Cloud Run Admin API's `jobs/<job>:run` with an OAuth
    token for the job's own account, which holds `roles/run.invoker` on
    that job alone and so may run only it. A schedule that is off leaves
    the Cloud Run job, which runs on demand, and neither the scheduler job
    nor the grant.
  - `stack run` runs an execution of the job as the last deploy left it,
    with no overrides, after checking that it runs the image the deploy
    manifest records, and refuses one that runs another, as during a
    deploy. It waits for the execution's end, retries included, and on a
    failure reports the last try's error: the error of its `job failed`
    line, or its panic, which it reads from Cloud Logging as the migration
    job's error is read (D46), with Cloud Run's account of the try and the
    URL of the logs.
  - Bootstrap enables Cloud Scheduler for an environment that runs a
    schedule, and gives `deployer` Cloud Scheduler's admin role (section
    7.3). The migration job gives a job's IAM database user its privileges
    as it gives a server's (section 8.4).
  - A job that runs on every deploy runs as an execution of its Cloud Run
    job in the deploy's jobs step, through the job runner `stack run`
    uses: the Cloud Run job as the rollout left it, with no override,
    after checking that it runs the image the rollout pinned, and the
    last try's error read from Cloud Logging when it fails. Its graph is
    the one it has without the setting. The Cloud Run job resource can
    start an execution itself when it is created or updated
    (`runExecutionToken`, `startExecutionToken` in the pinned schema),
    and the deploy does not use it: the execution would start in the
    job's own rollout wave, before the servers of later waves run; the
    graph would need a token that changes on every deploy, which no
    schema gives it, so every plan would update the job; Pulumi's update
    would wait on Cloud Run's readiness and report Cloud Run's account
    of a failure, not the job's error; and a failed execution would leave
    the job's node failed in the provisioner's state, where the next
    deploy, with the same token, would not run it again.

Workers, which run until stopped, handle queues (section 8.8).

### 8.8 Queues and workers

A queue is data, so it lives in a database (D53). A DB service's schema
declares one with `@queue` on a message class. The database the stack
places that service on is its backing, in the service's dialect.

```ts
// shop-db (DB service)
@queue({ retries: 5, backoff: "30s" })
export abstract class OrderPlaced {
  orderId: Identity.UUID;
}

// shop-orders (API service), which imports OrderPlaced from shop-db
@worker({ queue: OrderPlaced, concurrency: 4 })
export abstract class FulfilOrders {}
```

- **Declaration.** `@queue` comes from `@superschematic/db` and goes on a
  class of a DB schema, whose fields are the message's. Every argument is
  optional: `retries`, how many times a message whose handler fails is
  handled again before it is dead, five unless set; `backoff`, how long a
  message that failed once waits before it is due again, thirty seconds
  unless set; `maxBackoff`, the longest a failed message waits as each
  failure doubles the wait (D68), the backoff or more, an hour unless set
  or the backoff when that is longer; `lease`, how long a claim holds a
  message unless its worker extends it, a minute unless set; and
  `retain`, how long a done message stays before a worker removes it, a
  week unless set, where `0s` keeps none. Every duration is whole seconds
  as Go writes them (`90s`, `5m`, `168h`), and `retain` alone may be zero;
  verification refuses a `maxBackoff` under the backoff, in every form.
  The class stays a type, the message, with the role
  `EmbeddedStruct`, so every language's types declare it, and the IR
  records the queue on it (`ir.TypeDef.Queue`, `ir.QueueDef`), which the
  data forms write as `queue:` beside the fields. A message's fields are
  values: a scalar, an enum, a list or map of them, or a JSON value such as
  a `@jsonField` type. Verification refuses a reference to a table, a
  `@key`, a generated field, an index, a field that takes one of the
  queue's own columns' names (`createdAt` is `created_at`), and a queue in
  any schema but a DB's.
- **Storage.** sqlgen writes the queue's table after the tables, named
  after its class in snake case with `_queue` (`order_placed_queue`):
  `id`, a UUID; a column per field, as a table's field becomes one; then
  `state` (`ready`, `claimed`, `done` or `dead`), `attempts`, `due_at`,
  `claim_expires_at`, `claim_token`, `last_error`, `created_at` and
  `updated_at` (`ir.QueueColumns`). A partial index serves each half of a
  claim, `due_at` where the state is ready and `claim_expires_at` where it
  is claimed, and a third the prune, `updated_at` where it is done:
  nothing changes a done message, so its `updated_at` is when it was done,
  and the table needs no column of its own for it. The migration plan
  (D27) carries the table as any table, in every dialect the service
  lists, the SQLite model included.
- **Enqueue.** The DB's Go ORM writes `queues.go` with a typed
  `Enqueue<Queue>(ctx, tx, msg)` per queue, which takes the caller's
  `TxInterface`: the message commits with the writes that caused it, or
  not at all. `Enqueue<Queue>In(ctx, tx, msg, delay)` writes one that is
  due `delay` after the database's clock, which no worker claims before
  (D80); the TypeScript `enqueue` takes `{ delaySeconds }` and the Rust
  `enqueue_in` a `Duration` for the same, and all three write `due_at`
  with the statements' `dueIn`. Each field reaches its column as a table's does through a
  repository's `CreateOne`, and an optional field that is unset, or a
  required list that is nil, takes its column's default. A location
  (`Geo.Location`) goes to its `POINT` column as a `pgtype.Point`, x the
  longitude and y the latitude, and a duration (`Temporal.Duration`) to
  its `INTERVAL` column as a `time.Duration`, which pgx writes as its
  whole microseconds, so the sign of `-1h2m` holds for the whole; a claim
  reads an interval back with a day as 24 hours and a month as 30 days,
  as pgx does. A list of either, a `POINT[]` or an `INTERVAL[]` column,
  crosses element by element (#638); on SQLite a list of durations does
  and a list of locations has no queue.
- **The TypeScript client.** There is no TypeScript ORM, so the DB's
  TypeScript types package carries each queue as data in `queues.ts`,
  which its `package.json` exports as `./queues`, as it carries the
  identity descriptor (D50): `orderPlacedQueue`, a
  `QueueDefinition<OrderPlaced>` with the queue's table, its arguments,
  the column each field writes, and its statements on Postgres. One
  function, `sqlutil.PostgresQueueStatements`, writes those statements for
  the Go ORM's `queues.go` and for `queues.ts`, so the two run the same
  SQL: they claim, complete, fail, extend and release each other's
  messages under each other's tokens. The file imports nothing but the
  message's type, so the types package gains no dependency. The HTTP
  runtime's `./postgres` entry runs a definition:
  `enqueue(client, orderPlacedQueue, msg)` writes the message in the
  transaction `client` runs, and `postgresQueue(pool, orderPlacedQueue)`
  returns the claims below, with `ClaimLostError` for a lost claim. A
  field writes its column as the Go ORM writes it, classified alike: a
  JSON field its JSON text, an unset optional field or list nothing, so
  the column's default, and an unset enum its schema default. A field
  marked `point` writes its location as `(lon,lat)`, and one marked
  `interval` its duration as its whole microseconds,
  `[-]H:MM:SS.ffffff`, a nanosecond remainder truncated toward zero, as
  the Go ORM's `time.Duration` goes. Read back, each column is what the
  TypeScript types hold: a timestamp a `Date`, a date its `YYYY-MM-DD`
  text, a 64-bit integer a number, a JSON column its value, a `POINT` the
  location `{lat, lon}`, and an `INTERVAL` its duration in the scalar
  core's canonical text (`1h30m0s`, `1.5s`, `250us`), a day 24 hours and a
  month 30 days. The Rust types' `queues.rs` carries the same definitions
  as JSON, and the Rust runtime's `queue` module writes and reads each
  column alike, by its type (D65). A queue whose message holds a value the
  client cannot write and read back yet, a union or a list of locations
  or durations, is left out of `queues.ts`, which says why.
- **Claim.** `<Database>.<Queue>Queue()` returns the queue's claims: `Claim`
  takes up to n messages that are ready and due, or claimed past their
  claim's expiry, with `FOR UPDATE SKIP LOCKED`, gives each a new claim
  token (`gen_random_uuid()`) and one more attempt, and returns each with
  its typed message; `Complete` marks one done, or deletes it when the
  queue's `retain` is zero; `Fail` records the error and makes it due
  again after `backoff × 2^(attempt−1)`, capped at `maxBackoff`, computed
  in the statement from the row's attempts so every language agrees, or
  dead once its retries are spent; `Extend` holds a claim longer;
  `Release` gives one back, due at once, without counting the attempt.
  Each takes the message's ID and its claim's token and returns
  `ErrClaimLost` when another claim took the message since. `Prune(ctx,
  limit)` deletes up to `limit` messages done for the retention or longer,
  the oldest first, with `FOR UPDATE SKIP LOCKED`, and returns how many;
  it never deletes a dead message, which waits for an operator. A message whose last attempt's claim expired is dead, so
  a message that kills its worker every time stops coming back. Times are
  the database's clock. Delivery is at least once, and handlers are
  idempotent. A database the environment places on SQLite claims as the
  next item says; resolution refuses a worker whose queue's database is
  of another dialect, or on a platform that says no worker claims there
  (`PlatformSpec.NoQueueClaims`), as `cloudflare.d1` does.
- **On SQLite.** A DB service that lists the sqlite dialect carries each
  queue's statements on SQLite beside Postgres's (D53, amended):
  `sqlutil.SQLiteQueueStatements` writes them, with the same parameters by
  number (`?1`, `?2`), states, attempts, lease, backoff and retention.
  SQLite has one writer at a time and no `FOR UPDATE SKIP LOCKED`, and
  needs none: each statement is one `UPDATE` or `DELETE`, which takes the
  write lock before it reads a row, and a claim is one `UPDATE ... WHERE id
  IN (the due messages, oldest first, up to ?1) ... RETURNING`, so two
  workers that claim at once take different messages. A claim reads
  whether a message is due first (`due`), so an idle poll takes no write
  lock. Times are text in RFC 3339, UTC, to the millisecond, the form the
  SQLite model's default writes, so they compare as text; the backoff
  doubles with a shift, since SQLite's `power()` is optional. The runtimes
  open the file in write-ahead logging and begin a write transaction
  IMMEDIATE, so a server's transaction that reads, then enqueues, waits for
  a worker's write lock rather than failing. On either database, a claimed
  row that does not read into its message is failed alone with `the
  message could not be read`, and the others reach their handlers. A message crosses through its JSON form,
  each field as its definition marks it: a JSON value or a list as JSON
  text, a UUID (`uuid`), base62 or hyphenated, as its lowercase hyphenated text, a timestamp
  (`timestamp`) in RFC 3339 in UTC with its fraction kept, a boolean
  (`boolean`) as 1 or 0, and a duration as its canonical text. A location
  has no storage on SQLite, so a queue that holds one has no statements
  there, and a `BYTEA` field none yet. `queues.ts` carries them as
  `sqliteStatements`, `queues.rs` as the same member, and the Go ORM
  writes `queues_sqlite.go`, whose `Enqueue<Queue>SQLite(ctx, tx, msg)`
  takes a `*sql.Tx` and whose `New<Queue>SQLiteQueue(db)` claims over a
  `*sql.DB` of any driver, opened with a busy timeout and in WAL. The
  TypeScript runtime's `./sqlite` and `./d1` entries export
  `enqueueStatement(db, queue, msg)`, the statement a caller adds to the
  batch whose writes caused the message, since a `SqlDatabase` has no
  interactive transaction, and `./sqlite` alone `sqliteQueue(db, queue)`,
  the claims over one. The Rust runtime's `sqlite` feature adds
  `queue::enqueue_sqlite`, through a rusqlite connection or transaction,
  and `queue::SqliteQueue`, which the worker loop runs as it runs a
  `PostgresQueue`. On the local target a TypeScript or a Rust worker of a
  sqlite-first database claims on the environment's SQLite file
  (`local.worker-sqlite`), beside the server that enqueues, each process
  with a connection of its own that waits five seconds for the other's
  write lock. A Go worker there is refused, since it claims on Postgres
  alone, while its server and its jobs open the file (D64, D116); its
  client is proven by the parity test. A Rust worker on a SQLite file is a function its host
  calls (D116): `worker::SqliteWorker::drain`, with a connection, the time
  and a limit, claims and runs what is due, a message at a time, and
  answers how many it ran and when the next falls due. It needs no async
  runtime: a host with none calls it on a thread of its own and sleeps
  until that time, or until a commit of its own process wakes it, which
  the runtime's SQLite file signals after each write it commits
  (`orm::sqlite::Database::wake`, a `worker::Wake`); a write another
  process made is heard at the next poll. `worker::run_drain` is the loop
  over it on tokio, which a stack's Rust worker runs. A drain prunes each
  queue as the claim loop does (D68), by the times it is given, and
  extends no claim, so a handler has its queue's lease to finish. D1 claims nothing: it is reached through a Worker's binding
  alone, and Workers runs no claim loop.
- **Workers.** `@worker` comes from `@superschematic/api` and goes on a
  class of an API schema that holds nothing: `queue`, the `@queue` class,
  required, imported from the API's database; `concurrency`, how many
  messages an instance handles at a time, one unless set; and `grace`, how
  long a stopping worker lets its running handlers finish, eight seconds
  unless set, under the ten Cloud Run gives a container after SIGTERM. The
  IR records it in `Schema.Workers` (`ir.Worker`), and the data forms
  under `workers:`. The queue must be a queue of the database the API
  connects to, its `authDb` or its one DB dependency, which the API's
  build and resolution both check, so the worker already has the
  connection.
- **Code.** The API generator writes a `Workers` interface with a method
  per worker, `FulfilOrders(ctx context.Context, msg shopdb.OrderPlaced)
  error`, the message typed from the database's Go types, and
  `WorkersConstructor`. The scaffold writes `NewWorkers` and a method that
  returns the not-implemented error, which fails each message. A stack's
  build refuses an implementation that predates its workers, with no
  `NewWorkers`, printing what to add (section 8.5). A TypeScript API's
  `deps.ts` declares `Workers`, a method per worker in camel case,
  `fulfilOrders(message: OrderPlaced, signal: AbortSignal):
  Promise<void>`, the message typed from the database's TypeScript types,
  which the API's build then requires, and `WorkersConstructor`; the
  scaffold exports `createWorkers`, and an implementation that exports
  none fails the stack's build, as one without `createJobs` does.
- **Deployable.** Each worker of an API in the stack is a deployable of
  kind `worker`, named as a job is (`shop-orders-fulfil-orders`,
  `ir.WorkerDeployableName`). Its edges, its config, its secrets, its env
  and its identity are its API's, as a job's are (section 8.7): it serves
  its API in a callee's callers field, so `from: [ShopOrders]` admits it.
  It rolls out after its callees, in a wave after the migrations, as a
  server does. It is never exposed.
- **Settings.** An environment's settings change how it runs: `{ of:
  ShopOrders, worker: "FulfilOrders", instances, concurrency, enabled }`,
  typed through the handle's fourth type argument (section 4.3), beside
  the platform's settings. `instances` is how many run, one unless set;
  `concurrency` replaces the decorator's; and `enabled: false` runs none,
  and its queue's messages wait. `maxInstances` is the most a target may
  run as the queue's depth grows, `instances` then the fewest, zero
  among them (D53, amended): gcp scales a worker pool within it (the
  worker scaler, below), Cloudflare refuses it, since a drainer's
  `instances` are already claim loops that exit on an empty queue, and
  local runs one process whatever it says. Resolution gives a worker with
  a range its queues' tables (`ir.ResolvedWorker.Tables`), whose messages
  a scaler counts. A member of a parameterized environment
  runs one instance unless its settings say otherwise. Resolution records
  what runs on the deployable (`ir.ResolvedWorker`): its API and class,
  its queue and the database that holds it, the instances, the
  concurrency and the grace, and for a worker in drain mode its mode and
  its idle time.
- **Drain mode.** A worker's settings take `mode`: `pool`, the default,
  whose instances keep running, or `drain` (D145). A worker in drain mode
  runs as a job: its entrypoint claims as a pool's instance does and exits
  0 once no message was ready or held for `idle`, thirty seconds unless
  the settings say (`ir.DefaultWorkerIdleSeconds`), and none falls due
  within its horizon, five minutes, so a queue that is empty runs
  nothing. `instances` is then how many of it may run at once,
  and `maxInstances` beside it is refused, as is `idle` on a pool's
  worker. A behavior worker drains too: its claim loops take one slot
  for them all, of its first queue, and stop together, and its wakes are
  given under each of its queues. The core names no provider. It gives a
  platform three things to build on:
  - the worker's mode in its run, and three variables its entrypoint
    reads (`ir.WorkerModeVariable`, `ir.WorkerIdleSecondsVariable`,
    `ir.WorkerSlotsVariable`): `WORKER_MODE=drain`, the idle time in
    seconds, and how many may run at once. With no `WORKER_MODE`, or
    `pool`, the entrypoint polls until it is stopped, so one image runs
    in either mode;
  - the wakes. Nothing of a drain worker runs while its queue is empty,
    so an enqueue has to start it. The resolver cannot see which code
    enqueues, so each deployable that runs an API's code, a server, a
    job, a worker or an app, with a sql edge to the queue's database,
    but the worker itself, holds the worker among its `Wakes`
    (`ir.ResolvedWake`: the worker, its queue's class, its platform and
    the name that platform gave it), and the worker holds each of them
    in `WokenBy`. A platform that can start the worker gives each such
    deployable `QUEUE_WAKES` (`ir.QueueWakesVariable`), a JSON object
    that maps a queue's class to the list of its wakes, each an
    `ir.QueueWake`: a URL to `POST` an empty JSON object to, and where
    the bearer token comes from, a URL to `GET` with headers that answers
    `{ access_token, expires_in }`. A worker another target runs, or a
    platform with no wake, leaves the variable out. The queue clients
    send a wake after an enqueue's statement: the Go ORM's (`OnEnqueue`),
    the TypeScript runtime's (`queue-wake.ts`) and the Rust runtime's
    (`wake`). A behavior worker's queues are filled by the behaviors'
    core and by its table's change trigger, so each language's rules
    adapter wakes them once a command's unit has applied: the event
    queue of each event, the deadline queue of each deadline armed due
    within five minutes (`rules.WakeHorizon`, Rust's `WAKE_HORIZON_MS`),
    and the change queue of each row written, through the host's wake
    (Go's `rules.Host.Wake`, Rust's `Host::with_wake`), which the
    generated code gives the queue client's; the repositories' writes
    past the core wake the change queue too;
  - the slots. `sqlutil.PostgresQueueStatements` writes one more
    statement, `slot`, `SELECT pg_try_advisory_lock(hashtext('superschematic.drain.<table>'), $1::int)`,
    which the Go ORM's `<Queue>Queue.Slot(ctx, slots)` and the TypeScript
    `postgresQueue(...).slot(slots)` run for slot 1, 2 and on, on a
    connection of the worker's own that it keeps while it runs: the first
    lock it takes is its slot, and none is every slot taken. The lock is
    the session's, so giving the slot back closes the connection, and a
    worker that dies gives it back as its connection ends. SQLite has no
    such lock, and a worker there takes no slot. And one more, `nextDue`,
    `SELECT EXTRACT(EPOCH FROM min(due_at) - clock_timestamp())::float8`
    over the ready messages due later, which the Go ORM's
    `<Queue>Queue.NextDue(ctx)` and the TypeScript
    `postgresQueue(...).nextDue()` run: the seconds until the first
    message that waits falls due, or none.

  The queue clients send the wake. The Go ORM's `queues.go` has
  `OnEnqueue(func(queue string))`, which every `Enqueue<Queue>` calls with
  the queue's class once its statement has run; a Go entrypoint whose
  database declares a queue builds a `wake.Notifier`
  (`runtime/http/go/wake`) from `QUEUE_WAKES` and gives the ORM its
  `Enqueued`. The TypeScript `enqueue` calls `wakeAfterEnqueue`
  (`queue-wake.ts`), which reads `QUEUE_WAKES` once per process. Both
  send a queue's wakes at most once in five seconds per process, in the
  background, hold a token until a minute before it ends, and log a wake
  that failed as a warning, `the wake of a queue's worker failed: its
  tick finds the message`: a wake is sent after the statement, not after
  the commit, is awaited by nothing and fails no enqueue. The Rust queue
  client sends none yet. Because a wake is a hint, a platform that
  provides one also starts the worker on a schedule, its tick, which
  finds a message a trigger enqueued, a retry or a delayed message (D80)
  that falls due later, and a message whose wake was lost.
- **Entrypoint.** The `server` generator writes a Go module per worker at
  `<output-root>/server/<stack>/<worker>/`, from the templates a server's
  and a job's share, with its image as theirs (section 8.2), the binary at
  `/worker`. Its `main`:
  - builds `Deps` as a server's does, and calls the implementation's
    `NewWorkers`;
  - runs `worker.Run` (`runtime/http/go/worker`), the claim loop, over the
    ORM's claims: it claims for its free slots, up to the concurrency
    that `WORKER_CONCURRENCY` gives, which the platform sets, or the
    decorator's; runs each message's method in a goroutine of its own and
    extends the claim every third of the lease while it runs; completes
    the message when the method returns nil and fails it when the method
    returns an error or panics; logs each outcome; and waits a second
    after a claim that found nothing, and longer, up to thirty seconds,
    after one that failed;
  - prunes the queue as it starts and every five minutes after
    (`worker.DefaultPruneEvery`): it runs the ORM's `Prune` with batches
    of a thousand (`worker.PruneBatch`), each with five seconds to answer,
    until a batch is short, and logs `done messages pruned` with `pruned`,
    or `pruning the done messages failed` with `pruned` and `error`, which
    the next prune tries again. Every instance of every worker of the
    queue prunes; a batch skips the rows another holds, and a row deleted
    once is gone, so they need no coordination;
  - on SIGTERM or SIGINT claims no more, lets the running methods finish
    within the grace, then cancels them, releases their messages and
    exits 0;
  - in drain mode (`worker.DrainFromEnv`, `worker.Options.Drain`) takes a
    slot of its queue before its first claim, through the queue's `Slot`,
    and returns at once when none is free (a behavior worker's
    `worker.RunAll` takes one for all its queues, of the first that has a
    `Slot`, and its loops share one idle clock); then runs the same loop, which
    ends, with `drained: no message was ready or held`, once a claim
    found nothing, no method runs and none has run or returned for the
    idle time, and the queue's `NextDue` reads no message due within the
    horizon (`worker.DrainHorizon`, five minutes). One due within it, a
    delayed message or a retry, the loop waits for, logging `idle, and
    waiting for a message due soon`, and claims again; one due later it
    logs and leaves to the tick. It stops its prune, gives the slot back
    and exits 0. Once every claim has failed for the idle time, the loop
    stops too, `worker.Run` returns an error that names the queue and the
    last failure, and the process gives its slot back and exits 1, so a
    task whose database is down does not hold its slot until its day's
    limit; a pool's worker retries until it is stopped, as before. A
    behavior worker's claim loops share one idle clock (`worker.RunAll`),
    so they stop together.

  A TypeScript worker's package (section 8.6) does the same on Bun: its
  `main.ts` loads the API's `EnvConfig` with `loadBackgroundEnvConfig()`
  where it has a callers field, calls the implementation's
  `createWorkers` and runs
  `runWorker` (`@superschematic/http-runtime/worker`), the twin of
  `worker.Run`, over `postgresQueue`'s claims, with the concurrency
  `workerConcurrency` reads from `WORKER_CONCURRENCY`, and prunes as Go's
  does through `postgresQueue`'s `prune`, and drains as Go's does, with
  the drain `workerDrain` reads from `WORKER_MODE`, `WORKER_IDLE_SECONDS`
  and `WORKER_SLOTS` and the slot `postgresQueue`'s `slot` takes. Each method gets a signal that
  aborts when the grace is over. JavaScript cannot stop a
  method that ignores it: its message is released all the same, and its
  outcome, when it comes, is logged and changes nothing, since the process
  exits once the loop stops.

  A Rust worker's crate (section 8.6, D65),
  `<rust_crate_prefix><stack>-<worker>-worker`, does the same on tokio:
  its `main.rs` loads the API's `EnvConfig` with
  `load_background_env_config()` where it has a callers field, calls the
  implementation's `create_workers`, reads its queue's descriptor from the
  constant the database's Rust types hold (`database_types::STOCK_LOW_QUEUE`
  through the API crate), and runs the HTTP runtime's `worker::run_worker`,
  Go's loop ported, over a `queue::PostgresQueue` of it, with the
  concurrency `worker::concurrency_from_env` reads from
  `WORKER_CONCURRENCY` and the resolved grace, pruning as Go's does. It logs `worker started`
  with the API, the class, the queue and the concurrency, and the loop's
  lines, which name the worker as `worker`, and `Shutdown` logs `shutting
  down` on SIGTERM, a line the Go and TypeScript workers do not write.
  Once the grace is over, a method still running is dropped where it
  waits, and its message released. Its image, as a Rust job's, holds the
  binary at `/<worker>` and no port. Over a database whose DB service
  lists sqlite first (D116), its `main.rs` opens the database's SQLite
  file for the API's `Deps`, builds a `worker::SqliteWorker` of the queue
  with the worker's method as its handler, and runs `worker::run_drain`
  over it on connections of the worker's own to the file, one per message
  it handles at a time, as `WORKER_CONCURRENCY` says: each drains in turn
  on tokio's blocking pool, where the method's future is driven, and
  sleeps until the next message falls due, a second at most, or until a
  write the worker's `Deps` commit wakes it. On SIGTERM it starts no
  drain and gives the running ones the grace; a method still running then
  is left to its claim's expiry. A behavior worker there (D103) runs the
  same loop over the worker its API crate's `behaviors` module builds
  (`<worker>_worker`): its table's deadline, change and event queues, in
  that order, each message run through the rules adapter's `sqlite` module
  in a transaction of the worker's connection its message is spent in, at
  the time the drain was given. A Rust job there opens the file as a
  server does.
- **Local.** `stack dev` runs each worker as a process with no port,
  a TypeScript one as `bun main.ts` and a Rust one from the binary its
  crate builds with cargo (D65), ready once it starts, its output
  prefixed with its name. Its exit stops the environment, as a server's
  does (section 8.3).
- **gcp.** A worker, in Go, TypeScript or Rust, is a Cloud Run worker
  pool (`gcp.cloudrunworker`, `gcp:cloudrunv2/workerPool:WorkerPool`, GA
  in the pinned pulumi-gcp 9.37.1), which has no port, no URL and no IAM
  of its own (section 7.2).
  It scales manually to the worker's instances, and to zero when the
  environment turns the worker off, which keeps the pool and its pinned
  image. A worker pool has no autoscaling of its own, so a range of
  instances, `maxInstances` over `instances`, is moved by the worker
  scaler (below). Its account connects as a server's does, and the migration job
  grants its IAM database user read and write privileges, since the
  deploy's migration plan lists every deployable with a sql edge to the
  DB service. A grace of ten seconds or more is refused, since Cloud Run
  kills an instance ten seconds after SIGTERM. A worker pool's CPU is
  always allocated, so `cpu` takes one or more. Bootstrap needs no new API
  or role: `run.googleapis.com` is on for the Cloud Run types, `deployer`'s
  `roles/run.admin` manages worker pools, and `planner`'s `roles/viewer`
  reads them. A worker in drain mode (D145), in any language and a
  behavior worker among them, is no worker pool: it is a Cloud Run job, `<worker>.job`, named and configured
  as the pool would be, of one task with no retries and a day to run,
  with `WORKER_MODE`, `WORKER_IDLE_SECONDS` and `WORKER_SLOTS`, the
  last its `instances`. Its tick is a Cloud Scheduler job, `<worker>.tick`,
  named as the worker is, that runs the job in UTC every `tick`, the
  cross-target worker fallback schedule setting (five minutes unless set on
  `gcp.cloudrunworker`), as the
  worker's own account, which holds `roles/run.invoker` on the job
  (`<worker>.tick-invoker`), as a scheduled job's account does. A tick is
  minutes that divide an hour, or an hour, since scheduled fallbacks take a
  cron schedule and the tick bounds how late a retry or a delayed message
  runs that falls due past the worker's horizon; a longer one is
  refused. For each deployable in the worker's
  `WokenBy` that runs on Cloud Run, the worker lowers
  `<worker>.woken-by.<deployable>`, `roles/run.invoker` on the job for
  that deployable's account, and that deployable's container takes
  `QUEUE_WAKES`, whose wake is the Cloud Run Admin API's
  `jobs/<name>:run` and whose token is its metadata server's. The grant
  is the worker's node because the job rolls out in the worker's wave,
  which may be after a waker's, and the wake names the job by its
  resource name, not by its node's output, so a server the worker calls
  does not wait for the worker. A waker that rolls out first sends wakes
  the job refuses until the worker's wave, which the tick covers. A drain
  worker the environment turns off keeps its job and has no tick and no
  grant. `deployer`'s `roles/run.admin` and
  `roles/cloudscheduler.admin` manage all of it, as they manage a
  scheduled job's.
- **The worker scaler (gcp; D53, amended; #688).** Cloud Run's worker
  pools document a manual instance count alone, so a worker whose
  settings give it a range is scaled by superschematic:
  - *Where it runs.* A Cloud Scheduler job per scaled worker,
    `<worker>.scale`, named as its pool with `-scale`, runs an execution
    of the stack's migration job every minute, as the `migrator`, with
    `superschematic-migrate scale --worker-pool
    projects/<project>/locations/<region>/workerPools/<pool>` (an
    override of the job's arguments, which `scaler.run`,
    `roles/run.jobsExecutorWithOverrides` for the migrator on that job
    alone, allows; one node every scaled worker of the environment
    shares). The migration job already reaches every database as the
    migrator, needs no new image, and works for a pool at zero
    instances, which nothing inside the pool could wake.
  - *What it reads.* The pool's annotation `superschematic.dev/scale`
    holds its scale document, which the deploy writes: the range, the
    worker's concurrency, the Cloud SQL instance and database by their
    nodes' outputs, the migrator's IAM database user, and the queues'
    tables. The scheduler's body is literal (Cloud Scheduler takes it
    base64-encoded), so it names only the pool, and a range in a
    parameterized environment, whose pool's name holds a parameter, is
    refused as unrealizable.
  - *What it decides.* Depth is the worker's queues' ready and due
    messages plus their claimed ones; desired is ⌈depth ÷ concurrency⌉,
    clamped to [`instances`, `maxInstances`]. It scales up at once, and
    down one instance at a time, each step after desired has stayed below
    the pool's count for five minutes (`migrate.ScaleDownAfter`), so a
    burst does not flap the pool. A count outside the range, after a
    deploy moved it, goes to its bound at once. Each run takes the pool's
    row of `superschematic_scaler`, a table the runner keeps beside its
    state tables in the queue's database, `FOR UPDATE`, so overlapping
    runs decide one after the other, and records the depth, the desired
    and set counts, when desired went below and when it last changed
    the count. No server is given privileges on it, and drift ignores
    it. It sets the count with `updateMask=scaling.manualInstanceCount`,
    which makes no revision.
  - *IAM: the migrator, narrowly.* The migrator holds the stack's
    worker pool scaler role, a custom role bootstrap creates
    (`<stack>_worker_pool_scaler`: `run.workerpools.get` and
    `run.workerpools.update` and nothing else), on each scaled pool
    alone (`<worker>.scaler`, a `WorkerPoolIamMember`). `update` is the
    narrowest permission that sets a count. It would let its holder
    change the pool's image or environment only with
    `iam.serviceAccounts.actAs` on the worker's account too, which a
    revision running as that account needs and the migrator does not
    hold; and the migrator's credentials are held only by the migration
    job's executions, the release's runner, and by whoever may act as
    the migrator, the deployer, who may already redeploy the worker. A
    scaler account of its own would hold the same grant, reached by the
    same runner and the same deployer, and would need an IAM database
    user and grants of its own on every database to read a depth: it
    narrows nothing the migrator's grant does not, so the design takes
    the migrator. A stack bootstrapped before the role existed is
    bootstrapped again before its first range.
  - *Deploys.* A scaled pool's node ignores its instance count once it
    exists (`ir.Resource.IgnoreChanges`, Pulumi's `ignoreChanges:
    [scaling.manualInstanceCount]`): a deploy creates it at `instances`
    and leaves the scaler's count after. Removing the range removes the
    ignore, so the next deploy writes `instances` again.
  - *Cost.* Each run is a job execution of a few seconds of one CPU, a
    minute apart: about 43,200 a month per scaled worker, a few dollars
    beside the always-allocated instance a range lets the pool give
    back, plus Cloud Scheduler's job. Only a worker with a range has a
    scheduler, so a stack whose workers run a fixed count pays nothing,
    and a parameterized environment's members, which would each pay it,
    cannot set one.
  - *Bounds.* `maxInstances` is the hard ceiling; a run is bounded at 50
    seconds; a run that fails (the database or the API down) changes
    nothing, and the next minute's tries again.
- **Dead messages.** A dead message stays in the table, with its last
  error, for an operator: `superschematic stack queue dead|retry|drop
  <environment> <db>.<Queue>` (section 11.1) lists the dead messages,
  the oldest death first up to `--limit`, with their total, each with its
  ID, attempts, last error, time of death (its `updated_at`, which
  nothing changes once it is dead) and columns; `retry` makes the IDs
  named, or every dead message with `--all`, ready, due now, with no
  attempts and no claim, its last error kept; and `drop` deletes them,
  `--all` taking `--yes`. A retry or a drop that names a message that is
  not dead changes none and says what each such ID is. `stack queue
  backfill` (D88) enqueues a message for each row each `@enqueueOnChange`
  of the queue would enqueue one for, with the trigger's insert as a
  statement per table, and prints how many. The statements are
  `sqlutil.PostgresQueueOperatorStatements`, beside the claims', each
  taking IDs as one text-array parameter, or on a database on SQLite or
  D1 `sqlutil.SQLiteQueueOperatorStatements` (D68), which take them as a
  JSON array, name the message's columns in a listing, and retry or drop
  the IDs named in one statement that changes each of them or none, since
  D1 has no transaction a refusal could roll back. The compiler holds no
  driver (D27), so the command writes them into a queue document
  (`internal/queueops`), which names its dialect when it is SQLite's, that
  the migration runner runs, `superschematic-migrate queue`, in one
  transaction, and prints its result as JSON. On the local target the
  runner reaches the database at the URL the environment resolves, on the
  Postgres container `stack dev` runs, or the SQLite file of a database on
  SQLite under the environment's state directory.
  On a cloud target the command runs the document on the deployed run's
  database through the target's queue runner (`TargetSpec.Queues`,
  `registry.QueueRunner`), and refuses a target with none and a run never
  deployed. On gcp it is one execution of the migration job (section
  8.4): the document under the run's migration documents, and
  `superschematic-migrate queue --cloud-sql <instance> --cloud-sql-user
  <migrator> --database <name> --result gs://<state>/superschematic/queue/<stack>/<run>/<id>.json`,
  `<id>` 128 random bits. The job runs as the last deploy left it: the
  command never changes it, since the stack's deploys share it, and
  refuses a stack with no job yet. The runner reserves that object with an
  empty `<id>.json.reserved` marker before the queue changes, so a
  migrator that may not write it stops first, then writes its result there
  in place of stdout, since a listing's columns may hold personal data and
  the job's output goes to Cloud Logging; the command reads it once and
  deletes its version and the marker's. A deleted result stays
  restorable for the bucket's soft-delete window, seven days by default. Bootstrap lets `migrator` create objects under its
  stack's `superschematic/queue/<stack>/` alone, which it cannot read or
  replace, and gives the state bucket a rule that deletes what is under
  `superschematic/queue/` a day after it was written; the command sets
  that rule too before it runs. A failed execution reports the runner's
  error from Cloud Logging, as a failed migration does (D68, amended).
  On cloudflare the runner runs on the deploying machine against the
  origin of a database on Hyperdrive, as its migrations do (section 18.6,
  D96). The generated CI runs the same commands from a workflow of their
  own that someone dispatches, `<stack>-queue.yml` (section 11.3, #673):
  `--check` resolves and checks an operation and runs nothing,
  `--prepared` reads the sidecar documents `stack prepare` wrote, `dead
  --redact` prints no message and no last error, and `retry` and `drop`
  take IDs in `--ids` too.

Claims on SQLite run in Go, TypeScript and Rust (D116, #717), and on D1
in TypeScript on Workers (#702), each in the write's turn, and a SQLite
queue answers its next due time as Postgres does (#618).

A table's work-queue behaviors (D104) run on the behaviors' core, in the
repositories and the table's `@behaviorWorker`. A stack does not deploy
the engine.

#### Derivers (D74, D146)

A deriver fills the Derived fields (D73) of the tables of an API's
database that implement Derived (D103, D146). It is declared on an empty class of the API, like a worker, and
has no queue: the stale fields are its queue.

```ts
import { deriver } from "@superschematic/api";

// Fills in each Ticket's category, priority and summary.
@deriver({ schemas: ["Ticket"], concurrency: 4, batchSize: 50 })
export class TriageTickets {}
```

- **What it derives.** `schemas` names tables of the API's database
  that implement Derived: every such table when it is absent. A deriver
  fills them through their repositories. The build refuses an API whose
  database has no table that implements Derived, a named type that does
  not, and a deriver that derives nothing.
- **The project's code.** The API generator writes a `Derivers` type with
  one method per derived field of each schema, typed by the field: the
  item's `inputs` are the field's `from` fields with their own types,
  each optional, and the answer's value is the field's own type. The
  implementation exports `createDerivers` (TypeScript), or declares
  `create_derivers` (Rust) or `NewDerivers` (Go), beside its `create`
  or its `New`, and the scaffold writes
  one with every method failing. A method calls a model, mapping the
  item's `model` label to a provider's model through the API's own
  config, and holding the answer to the item's `output`, the field's
  JSON Schema.
- **The deployable.** `<api>-<deriver>` in kebab case, as a worker's
  name is, in its API's language: Go, TypeScript or Rust. Its edges,
  config, secrets and identity are its API's. A method that throws or
  returns an error settles as a failure, which Derived counts as an
  attempt.
- **Its loop** (D146). The deriver opens no engine. Its entrypoint
  opens the database's repositories as the deployable's name holding each Derived config's `permission` (`withBehaviorCaller` in
  TypeScript, the ORM's `WithBehaviorCaller` in Go, `with_caller` in a
  transaction of the pool per call in Rust), and runs its HTTP runtime's
  loop (`runDeriver` of `@superschematic/http-runtime/deriver`,
  `deriver.Run` of `runtime/http/go/deriver`, `deriver::run_deriver` of
  the Rust runtime) over each table's `staleDerivations` and
  `settleDerivations`: the same
  loop, which pulls again after five seconds when a pass settles
  nothing, a table having no commit to wake it, holds each answer to
  what a settle takes so that a bad one fails its own field, and waits
  out a table whose pull or settle fails for a reason time cures, a
  second, doubling to thirty; a refusal of the core's other than busy
  ends it with the error. The repositories run on
  Postgres, so the database lists `postgres` first.
- **Its principal.** The deployable's name as the subject, holding each
  Derived config's `permission`. It meets no access policy: the core
  asks the config's permission of its pulls and its settles.
- **Settings.** `{ of: Api, deriver: "TriageTickets", enabled?,
  instances?, concurrency? }`: `instances` is 0 or 1, and `concurrency`
  how many answers run at a time.
- **Targets.** `local` runs a process with no port. gcp runs a Cloud Run
  worker pool of one instance. cloudflare refuses a deriver, whose loop
  lasts as long as its process, since a Worker runs only per request.

### 8.9 Buckets

A bucket is object storage, a service of the core kind `Bucket` (D54).
An API lists the buckets it uses in its config, by handle, as it lists
its `calls`:

```ts
// schemas/services/shop-media/schema.config.ts
export default defineConfig({ name: "shop-media", kind: SchemaKind.Bucket, outputs: {} });

// schemas/services/shop-api/schema.config.ts
export default defineConfig({ name: "shop-api", kind: SchemaKind.API, authDb: ShopDb, buckets: [ShopMedia], ... });
```

- **Kind.** A Bucket service's config is all it has: its name, its kind
  and an empty `outputs`. It declares nothing in schema files, which the
  kind refuses, and generates nothing, but it has a sentinel, which the
  configs that list it import. A Bucket config that sets `public`,
  `authDb`, `dependencies` or an output is refused: a bucket is private,
  names no service, and takes what differs per environment as its
  platform's settings. `buckets` is valid on an API's config only, each
  entry a Bucket service's handle named once, and the IR records it as
  `Schema.Buckets`. The build plan checks each handle's kind, and `build
  --with-deps` builds the bucket with its API, but no build step waits on
  it.
- **Deployable.** Each Bucket service the stack reaches through an API's
  `buckets` is a deployable of kind `bucket`, named after its service,
  which a settings element names by its handle (`{ of: ShopMedia,
  versioning: true }`). It takes no `env`, is never exposed, and its
  resources land in the infrastructure step. An API's server, jobs and
  workers each get a `bucket` edge to every bucket the API lists (D53). A
  server's buckets are the union of its APIs'
  (`ResolvedDeployable.Buckets`), so a server that serves two APIs
  listing one bucket has one edge to it and one field.
- **Derived value.** A bucket edge derives an `ir.BucketConnection`:
  `name`, the bucket's name with its provider, and `endpoint`, the base
  URL of an emulator that serves the provider's API in its place, set
  locally and nowhere else. It holds no credential. The field is
  `{SERVICE}_BUCKET` (`[derived_fields] bucket`), its variables
  `SHOP_MEDIA_BUCKET_NAME` and `SHOP_MEDIA_BUCKET_ENDPOINT`, which Go's
  `stackconfig.LoadBucket`, TypeScript's `loadBucket` and Rust's
  `stackconfig::load_bucket` read, held to one encoding by the shared
  vectors (D51, D57).
- **Code.** `Deps` gains a field per bucket the API lists, of the HTTP
  runtime's provider-neutral type: Go's `bucket.Bucket`
  (`runtime/http/go/bucket`), TypeScript's `Bucket`, Rust's
  `Arc<dyn bucket::Bucket>`. It puts an object
  from a stream, gets one as a stream with its metadata, deletes one,
  lists a page of the objects under a prefix with a token for the next,
  and signs a URL that lets its holder GET or PUT one object, with no
  other credential, for up to seven days, a PUT with the content type the
  signature names. A missing object is `bucket.ErrNotFound`,
  `ObjectNotFoundError`, or `BucketError::NotFound`. Each refuses before
  any request a name that is empty, longer than 1024 bytes or holds a
  carriage return, a line feed or a NUL, and a URL's expiry out of range;
  Rust's takes a URL's expiry in whole seconds, as TypeScript's does.
- **GCS.** The implementation is GCS's, which reaches the local emulator
  too. The entrypoint of a Go server or job whose APIs list a bucket gets
  `buckets.go`, written beside `main.go` as `cloudsql.go` is, and its
  `go.mod` requires `cloud.google.com/go/storage`; one whose APIs list no
  bucket links nothing of Google's. Every bucket connection is GCS's
  today, gcp's and the local emulator's, so the build decides by the
  bucket alone, where Cloud SQL's connector is decided per environment.
  `buckets.go` opens each bucket with the runtime's `bucket.Open`, handing
  it the GCS opener it writes. A TypeScript server opens each with
  `openBucket` from the HTTP runtime's `./buckets` entry, which imports
  the `./gcs` entry, whose `@google-cloud/storage` is an optional peer,
  only for a connection on GCS, and its `package.json` depends on it only
  with a bucket. A Rust server, job or worker opens each with
  `bucket::open`, which calls `gcs::open_bucket` behind the runtime's
  `gcs` feature, which its crate turns on only with a bucket.
- **Other providers (#1088).** A connection whose `<field>_PROVIDER`
  names s3, azure or local opens on that provider in all three languages,
  under the `<field>_PREFIX` it names. `ir.BucketConnection` holds each
  member a provider reads (`provider`, `root`, `prefix`, `region`,
  `pathStyle`, `account`, `url`), so `values-schema.json` lists every
  variable and a connector may derive them; the lowering refuses a
  provider it does not know, a root on any provider but local, local
  without one, and `url` beside a member it stands in for. Two targets
  derive local: the local target's `local.directory` platform, which a
  setting chooses (`{ of: ShopMedia, platform: "local.directory" }`) and
  which keeps the bucket in `buckets/<bucket>` under the environment's
  state directory, created as `stack dev` applies, removed with
  `--remove-data`, and refused on the workerd runtime; and the embedded
  target's `embedded.directory`, its default (section 19.1). A Rust
  entrypoint on a directory is built with `--features bucket-local`; a
  Rust image's Dockerfile takes the providers as its `CARGO_FEATURES`
  build argument. No target derives s3 or azure: the environment sets
  their variables.
  Go's `bucket.Open` and TypeScript's `openBucket` call S3's and Azure's
  REST APIs with no SDK, signing S3's requests and URLs with SigV4 and
  Azure's with Shared Key or a SAS, and keep a local directory's objects
  on Rust's layout; TypeScript imports each provider's module only when a
  connection names it; Rust opens them through the runtime's `bucket-s3`,
  `bucket-azure` and `bucket-local` features, over `object_store`. The
  three readers hold the variables to the shared vectors, and each
  runtime's provider tests run one contract against a temporary
  directory, versitygw and Azurite.
- **GCS from Rust.** Rust's GCS bucket links no Google library, as Rust's Cloud SQL connection links none
  (D57): it calls Cloud Storage's JSON API over the runtime's reqwest
  client with an OAuth access token for the workload's account from the
  metadata server, kept until 3 minutes 45 seconds before it expires,
  uploads an object in one multipart request, reads one's metadata then
  that generation's bytes, and tries a read that fails with 408, 429 or a
  5xx twice more. A
  process opens each bucket once, for every API that lists it, and one
  client per endpoint. A connection with an endpoint, or a process with
  `STORAGE_EMULATOR_HOST` set, reaches an emulator with no credential; on
  GCS the client takes the application default credentials, on Cloud Run
  the workload's own account.
- **Private.** Buckets are private. A browser uploads or downloads an
  object directly through a signed URL, which also avoids Cloud Run's
  32 MiB request limit. A signed URL is a V4 one. On gcp, the client signs
  it as the workload's own account through IAM's `signBlob`, which needs
  the account to hold `roles/iam.serviceAccountTokenCreator` on itself;
  Rust's asks the metadata server for the account's email and IAM's
  credentials API for the signature, and a vector of
  `@google-cloud/storage`'s output holds its canonical request to
  TypeScript's. Against an emulator, the runtime signs a V4 URL for the
  emulator's host with a key the process makes once, which nothing
  checks, an RSA key in Go and TypeScript and an HMAC key in Rust:
  fake-gcs-server takes a PUT at an object's path only when it carries a
  V4 signature's parameters, and checks no signature.
- **CORS (D148).** A page's upload to a signed URL, or its `fetch` of
  one, is a cross-origin request, which the bucket must answer. A
  bucket's settings in an environment take `cors`, a list of
  `{ origins, methods, headers?, exposeHeaders?, maxAge? }`, in one shape
  on every platform that keeps a bucket: the core holds its JSON Schema
  (`registry.BucketCORSSchema`), which each platform puts in its settings
  schema, and reads the checked rules (`registry.BucketCORS`), which each
  platform writes in its provider's shape. An origin is a scheme and a
  host, or `*` alone; `maxAge` is a duration of whole seconds, a day at
  most. A rule that admits `PUT` from `*` is refused: the bucket is
  private and a page writes through a URL an API signed, so the rule
  names the origins of the pages that upload.
- **Local.** `stack dev` runs fake-gcs-server in a container beside
  Postgres, one per environment, with a bucket per Bucket service
  (section 8.3). The container keeps its objects between runs, and
  `--remove-data` removes them with it. The emulator answers a preflight
  for every bucket alike, from any origin, so a local site's page uploads
  with no setting, and the local bucket platform takes none. The request
  headers it allows beside its own are the environment's
  `storageCorsHeaders` value, which reaches it as `-cors-headers`.
- **gcp.** A bucket is a `gcp:storage/bucket:Bucket`, pinned at
  pulumi-gcp 9.37.1, on the `gcp.storage` platform, with uniform
  bucket-level access and public access prevention enforced. Its name is
  `<project>-<stack>-<bucket>` (`acme-staging-shop-shop-media`), since
  bucket names are global, at most 63 characters, and holds no `google`,
  which Cloud Storage refuses. Its settings are `versioning`, off unless
  set, `deleteAfterDays`, a lifecycle rule's age, and `cors`, which
  becomes the bucket's `cors`: a rule's `headers` and `exposeHeaders`
  are the one `responseHeaders` list Cloud Storage keeps, and its
  `maxAge` is `maxAgeSeconds` (D148). The connectors from
  a Cloud Run service, job and worker pool, in Go, TypeScript or Rust,
  grant the workload's account
  `roles/storage.objectUser` on the bucket and
  `roles/iam.serviceAccountTokenCreator` on itself, the right to sign as
  itself, one node however many buckets it reaches. A member of a
  parameterized environment gets a bucket of its own, with
  `forceDestroy`, which its destroy empties. `buckets-never-public`
  refuses a bucket that is not private (section 7.6), and bootstrap gives
  `deployer` Storage Admin (section 7.3).

### 8.10 Static sites

A static site is a directory a front-end build writes, served as files.
It is a service of the core kind `Site` (D55):

```ts
// schemas/services/shop-web/schema.config.ts
export default defineConfig({
  name: "shop-web",
  kind: SchemaKind.Site,
  calls: [ShopApi, ShopOrders],
  site: { build: "build", output: "dist", fallback: "index.html" },
});
```

Every member of `site` is optional: `build` is the package.json script
that builds the site, `build` unless set; `output` the directory it
writes, relative to the site's package, `dist` unless set; and
`fallback` the file, relative to the output, served for a path that names
no file, which a single-page application's router reads. A site with no
fallback answers such a path 404. A Site schema declares nothing; its
config may leave `outputs` out.

- **Source.** The site's code sits at its implementation path, the naming
  file's `[implementation_paths] site`, `web/{service}` unless set, a
  member of the Bun workspace (D51), so it imports the SDKs of the APIs it
  calls. The build writes a typed browser config there,
  `config.generated.ts`, on every build: `loadApis()` returns each API the
  site calls, by the camel case of its name, with its public `baseUrl` and
  `client(options)`, which builds the API's generated TypeScript SDK at
  that address with the SDK's other options, `auth` among them. The
  config imports each SDK, which validates through superscalar: `bun
  build --target=browser` takes superscalar's browser build through its
  `browser` export condition, with the WebAssembly module inlined and no
  plugin, so a page's Content-Security-Policy must allow
  `'wasm-unsafe-eval'` (D55, amended twice). An API whose config
  generates no TypeScript SDK has its `baseUrl` alone. When the package
  is missing, the build scaffolds a minimal site there once: an
  `index.html`, a script that loads the config, and a `package.json`
  that depends on each SDK and whose `build` script runs its `typecheck`
  script, `tsc --noEmit` over the site and the SDKs it imports, before it
  bundles them with `bun build`, which checks no type (D101). Its
  `package.json` also names Bun as its `packageManager` and lists the
  default output root's types packages, SDKs and form models as its
  `workspaces`, with the root's `overrides`, each by its path from the
  site, and a `bunfig.toml` beside it saves no lockfile. So `bun add`, and
  the shadcn CLI, which runs it, work in the site, whose workspace root is
  not above it; a `bun install` in the output root then records the
  dependency in the lockfile the project commits (#1050). A site
  whose `package.json` lacks an SDK the config imports, as one scaffolded
  before its config named the API, draws a warning from each build that
  names the line to add (D100); one whose build script is still the
  scaffold's from before D101 draws a warning naming the script to write.
- **Build.** The deploy runs the site's `build` script after a frozen
  install of the workspace. It digests the output as it digests a server's
  build context (D46): every file in path order, at the epoch, owned by
  root, with no link. It uploads the files under their digest when the
  digest is new, and keeps the files of every digest it uploaded. `stack
  build` builds and uploads the same way, and prints each site's digest
  as a `--site` flag, which `stack deploy` takes, with no build, to serve
  those files again: a rollback.
- **Edges.** A site gets a `site` edge to each API it calls. The API must
  be exposed, since a browser reaches it at its public address
  (`site-calls-unexposed`). The edge derives that address and nothing
  else (`ir.SiteEndpoint`): the browser carries its end user's token. A
  site rolls out a wave after the servers it calls.
- **Config.** One build serves every environment. The site reads
  `/__superschematic/config.json` when it loads, which the deploy writes
  per environment with each API's public address,
  `{"apis": {"shop-api": {"url": "https://shop-api.acme.dev"}}}`, read
  from the run's outputs once the servers it calls rolled out. It is never
  cached.
- **CORS.** Each API answers CORS for the origins of the sites that call
  it. Those origins are derived into a field of the API, `<API>_CORS`
  (`ir.CORSPolicy`, one variable, `<API>_CORS_ORIGINS`), as its callers
  are (section 9.2). The Go, TypeScript and Rust runtimes read it
  (`stackconfig.LoadCORS`, `loadCors`, `load_cors`) and check it
  (`runtime/http`'s `cors`; Rust's `SiteCorsLayer`, D57): a preflight from a listed origin is answered 204 with the
  origin, credentials, `Accept`, `Authorization` and `Content-Type`, the
  methods of the API's operations and a max age of ten minutes, and any
  other request from it carries the origin and credentials. Any other
  origin gets `Vary` alone, and the site's CORS does not answer its
  preflight: the request reaches the API, which answers it as it would
  with no site (D55, amended). An identity API's CORS answers the trusted
  origins of its identity config there, with the method and headers they
  ask for (D50), and an origin neither lists gets the API's 405
  (Go) or 404 (TypeScript), with no `Access-Control-Allow-Origin`. An
  origin that is both a site and trusted gets the site's answer. On a
  server that serves several APIs, a request is the API's whose routes
  take it, a preflight by the method it asks for. The vectors in
  `runtime/http/testdata/cors_parity.json` hold the three runtimes to one
  decision, which says whether the server answers a request itself, and
  the generated entrypoints wire it for each API a site of the stack
  calls, around the server and so outside each identity API's own CORS.
- **Publish.** A target publishes a site through its `Sites` seam
  (`registry.SitePublisher`): the files of a build under their digest,
  and the site's config for a run. The site's platform writes where it
  serves its files from into the graph with `ir.SiteDigestToken`, and the
  deploy pins it to the digest it publishes (`stackdeploy.PinSites`), as
  it pins an image, so the graph stays a function of the schemas. The
  deploy publishes a site before the wave that rolls it out applies, and
  the apply switches the site to the new files at once. The manifest
  records each site's digest (`sites`). A publisher that is also a
  `registry.ArtifactFetcher` has the deploy place each site's files
  beside the provisioner's program (section 18.5, D64).
- **Local.** `stack dev` builds each site once and serves the built
  directory and its config from a small file server, with the single-page
  fallback and the Cache-Control the gcp target gives each file (below),
  and prints its URL in the summary (section 8.3). A site whose config
  names a dev server (`site.dev`, D82) runs it instead, behind a proxy on
  the site's port that serves the dev server and each API the site calls
  under `/api/<service>`, so the page, its hot reload and its APIs share
  one origin and a cookie session needs no CORS; the deploy still builds
  the site.
- **One origin** (D91). A stack's `origins` (section 4.1) put a site and
  APIs it calls on one origin in every environment, not under `stack dev`
  alone. The site's platform, which must serve origins
  (`PlatformSpec.ServesOrigin`), serves each such API under
  `/api/<service>` on the site's public address, forwarded to its server
  with that prefix taken off, the query kept, the browser's `Host` passed
  on and `X-Forwarded-Prefix` set, as `stack dev`'s proxy forwards it
  (D82); every other path is the site's. The site edge derives the API's
  URL there, `ir.SiteOriginURL`, the site's public address and the path,
  which resolution checks and the site's config hands the page, so the
  SDK's code is the same in development and on a deploy. The resolved
  site lists the APIs of its origin (`ResolvedSite.Origin`), and each
  server of one names the site (`ResolvedDeployable.Origins`). An API of
  an origin needs no `expose` when its server runs on the site's
  provider, whose site platform reaches it; on another provider the
  generic connector derives its public address as the upstream the site
  forwards to (`SiteEndpoint.Upstream`), so it must be exposed. The API's
  CORS field leaves the site out. A cookie session then needs no CORS, no
  trusted origin and no `cookie.domain`: the identity runtime's
  cross-origin check sees `Sec-Fetch-Site: same-origin`, or an `Origin`
  whose host is the request's `Host`, and its default `__Host-` cookie is
  the site's host's alone. `stack dev` serves such a site from its proxy
  whether it runs a dev server or its build, with the origin's APIs under
  their paths and every other API the site calls at its own address.
- **gcp.** The site platform, `gcp.site`, gives each site a bucket of its
  own, `<project>-<site>`, and the publisher puts each build's files in it
  under the hex of their digest, `<hex>/index.html`, with a marker object
  after the last, so a prefix with the marker holds every file and is not
  put again; the config goes under the same prefix,
  `<hex>/__superschematic/config.json`. A backend bucket with Cloud CDN
  serves the bucket behind the load balancer that exposure builds (section
  7.2). The URL map rewrites `/` to `/<hex>/index.html` and every other
  path to `/<hex>/` and the path, `pathPrefixRewrite` with
  `ir.SiteDigestToken` until the deploy pins it, and applies in the site's
  rollout step: the deploy uploads, then the apply points the URL map at
  the new prefix, so the switch is one change, and a deploy given an
  earlier digest points back. A site with a fallback serves it for a 404,
  with 200, through the URL map's `defaultCustomErrorResponsePolicy`;
  since a load balancer with backend buckets alone serves no custom error
  response, the URL map sends one reserved path,
  `/__superschematic/none`, to a backend service with no backends. A
  file whose name holds a hash of its content, 8 or more lowercase hex
  digits with a digit and a letter, as the name's last part before its
  extension (`app.3f9a2c1d.js`), is served `public, max-age=31536000,
  immutable`: that name has that content in every build, whichever path
  the CDN keys it on. Every other file, HTML files and the fallback among
  them, is served `no-cache`, so the CDN asks the bucket whether it
  changed before it serves it, and the config `no-store`
  (`ir.SiteFileCacheControl`, D55, amended). Bun's base-36 hashes
  (`index-5psy29er.js`) are not hex, so a site the scaffold builds keeps
  every file `no-cache`. The bucket is
  readable by `allUsers`: a backend bucket reads only public objects for a
  browser's unsigned requests, so a project whose organization policy
  forbids public buckets cannot serve a site. With no domain, the site is
  served over HTTP at its load balancer's address (D55, amended). A site
  with an origin (D91) routes each API of it on the same load balancer: a
  serverless network endpoint group of the API's Cloud Run service and a
  backend service over it without Cloud CDN, so no answer of an API is
  cached, both in the site's rollout step, and two URL map rules ahead of
  the files' rule, `fullPathMatch: /api/<service>` and `prefixMatch:
  /api/<service>/`, with `pathPrefixRewrite: /` and `X-Forwarded-Prefix`
  added; the fallback then sits on the files' two rules, since the path
  matcher's would answer an API's 404 with the site's page. The page and
  its APIs share one host and one certificate. A server that only an
  origin serves takes load balancers' traffic, with its invoker check
  off, and has no load balancer of its own; an API of another provider
  with a static `http://` or `https://` FQDN root URL lowers to a global
  internet network endpoint group (`INTERNET_FQDN_PORT`), its global
  network endpoint and a backend service over it, with `hostRewrite` set
  to the upstream FQDN on its route rules (dynamic output upstreams, IP
  literals and non-root paths, queries or fragments are refused). Without a domain the origin is HTTP, where a browser keeps no
  `Secure` cookie, so a cookie session there needs a domain.

### 8.11 Trace export

Every server, job and worker exports its traces over OTLP when its
environment names a collector, and sets up nothing otherwise (D67). The
configuration is OpenTelemetry's standard environment variables, which no
schema names:

| Variable | Read as |
| --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | the collector's base URL; the exporter adds `/v1/traces`. Export is on when it or the next is set |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | the full URL of the traces, in place of the base |
| `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_TIMEOUT` and their `_TRACES_` forms | by each SDK's exporter |
| `OTEL_EXPORTER_OTLP_PROTOCOL` and its `_TRACES_` form | `http/protobuf`, the only protocol, or unset |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | over the defaults below |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `always_on`, `always_off`, `traceidratio` and their `parentbased_` forms; `parentbased_always_on` unless set |
| `OTEL_PROPAGATORS` | `tracecontext`, `baggage` or `none`; `tracecontext,baggage` unless set |
| `OTEL_SDK_DISABLED` | `true` turns export off |

A value a runtime does not support stops the deployable, naming the
variable, as a refused config field does. With export off, no exporter,
context manager or background thread starts, the tracer is a no-op, and
the deployable forwards no trace context.

Each entrypoint makes one call into its HTTP runtime first, with what only
it knows: `service.name` is the deployable's name, `service.namespace` the
stack, and `superschematic.deployable.kind` `server`, `job` or `worker`.
The entrypoint is one for every environment, so it knows neither the
environment nor the image: a target sets `deployment.environment.name` and
`service.version` in `OTEL_RESOURCE_ATTRIBUTES`. The call is Go's
`telemetry.Start`, TypeScript's `startTelemetry` from the runtime's
`./telemetry` entry, and Rust's `telemetry::start`, behind the runtime's
`otel` feature, which installs the JSON-line log too.

The spans, the first signal:

- **A request** to a server is a server span, but `/healthz` and `/readyz`,
  the child of an incoming `traceparent`, named `<METHOD> <route
  template>`, such as `GET /api/orders/{id}`: by the chi route in Go, the
  route Hono matched in TypeScript, and the most literal operation whose
  route takes it in Rust.
- **A call** on a `calls` edge is a client span, named by its method,
  whose context the call carries in `traceparent` and `tracestate`: the
  SDK client's `Transport` in Go, its `fetch` in TypeScript, and its
  `transport` in Rust. A callee's span is the call's child, so a request is
  one trace across the servers it reaches, in whichever languages.
- **A job's run** is a span named after its `@job` class, whose status
  records the run's error.
- **A worker's message** is a consumer span, `process <queue>`, the root of
  a trace of its own.

Each process flushes the spans still buffered before it exits: a server
once it drains, a job after its run, and a worker after its grace.

`stack dev` and `stack run` give each process the `OTEL_` variables of the
developer's shell but `OTEL_SERVICE_NAME`, which would name every
deployable alike, so a shell that points at a collector traces the whole
environment (section 8.3).

On gcp an environment's `telemetry` value turns export on for each
server, job and worker, and a deployable's `telemetry` setting turns its
own off or on (section 7.1, D67, amended). The target sets on its
container:

- `OTEL_EXPORTER_OTLP_ENDPOINT`: Cloud Trace's OTLP endpoint,
  `https://telemetry.googleapis.com`, unless `telemetry.endpoint` names a
  collector's;
- `OTEL_SERVICE_NAME`: the deployable's name, as the entrypoint's default
  is;
- `OTEL_RESOURCE_ATTRIBUTES`: `deployment.environment.name`, the
  environment, a preview member's name with its parameters;
  `gcp.project_id`, which Cloud Trace reads the spans' project from;
  `cloud.provider` and `cloud.region`; and `service.version`, the image,
  which the deploy pins to its digest as it pins the container's;
- with `telemetry.sampleRatio`, `OTEL_TRACES_SAMPLER=parentbased_traceidratio`
  and the ratio as its argument;
- with `telemetry.headersSecret`, `OTEL_EXPORTER_OTLP_HEADERS` from that
  secret (#644).

A collector that takes a credential, such as a vendor's API key, takes it
in a header, and the header's value is a secret: `telemetry.headersSecret`
names a stack secret, `<Type>.<FIELD>` as a `Secret<T>` field's identity
is (section 4.2), whose value is the headers in
`OTEL_EXPORTER_OTLP_HEADERS`' own form, `key=value` pairs joined with
commas, each part percent-encoded. It needs an `endpoint`, since the
headers are a collector's. The secret is one of the environment's like
any other: a deployable that exports reads it, so `stack secrets set`
asks for it, `stack plan` names it while it has no value, and the deploy
needs its value before the rollout; a `Secret<T>` field of the same
identity is that secret. On gcp the variable references the secret's
latest version in Secret Manager, as a field's does, with an accessor
grant for each account that exports; the Go, TypeScript and Rust runtimes
read it as OpenTelemetry's own variable, so none changes. A headers
secret that names an `authorization` header keeps a runtime from sending
the account's token, as any headers variable does. No value reaches the
graph, `environment.json`, the program or a log: a header without `=` is
refused naming the variable alone.

Cloud Trace's endpoint takes an OAuth access token, which expires within
the hour, so no fixed `OTEL_EXPORTER_OTLP_HEADERS` carries it. Each
runtime sends one itself to an `https` endpoint whose host is
`googleapis.com` or under it, and to that host alone, unless a headers
variable names an `authorization` header: the
access token of the workload's own account, from the metadata server
(`GCE_METADATA_HOST` when set), fetched again five minutes before it
expires. A deployable that exports to Cloud Trace gets the Cloud Trace
agent role on the project for its account, which holds
`telemetry.traces.write`; one that exports to a collector gets no role,
and reaches the collector as it reaches the internet, or through the VPC
when it calls another server. An account that does not export holds no
trace role, so code that calls Cloud Trace itself turns its deployable's
`telemetry` on. An `http` endpoint under `googleapis.com` is refused.
Metrics and trace-correlated logs go to the same endpoint, or to their
own signal's, from every Go, TypeScript and Rust process (#645); a Worker
exports traces alone.

On cloudflare an environment's `telemetry` value, `{ endpoint,
sampleRatio?, headersSecret? }`, turns export on for each server and job,
to that collector, and a server's or a job's `telemetry` setting turns its
own off or on; the target sets the same variables as `plain_text`
bindings, with `cloud.provider=cloudflare`,
`cloud.platform=cloudflare_workers`, `cloud.account.id` and the bundle's
digest as `service.version`, and the runtime's `./workers-telemetry` reads
them (section 18.5, D64, amended). A Cloudflare Container's
`service.version` is its image instead, which the deploy pins to its
digest as it does `CONTAINER_IMAGE`, as gcp's is (#644). A headers secret is a
`secrets_store_secret` binding, `OTEL_EXPORTER_OTLP_HEADERS`, naming the
environment's secret in its Secrets Store as a `Secret<T>` field's binding
does (section 18.4): `./workers-telemetry` awaits it at the first flush,
once per isolate, since a Worker runs no I/O at module scope, and drops
that flush's spans with a warning when the read fails or the value holds a
member without `=`; a Cloudflare Container's proxy awaits it with the
container's other variables, which now include the `OTEL_` bindings, for
the Go or Rust process (#644). A collector the target runs is not built
on either target.

### 8.12 Memory stores

A memory store is a Redis or Valkey server that the replicas of a stack's
servers, jobs, workers and derivers share, for data whose loss costs a
sample, never a record: a wake-up, a counter, a claim, a set of who is
present (D75). It is a service of the core kind `MemoryStore`. An API lists the stores it uses
in its config, by handle, and may name one of them its `rateLimitStore`:

```ts
// schemas/services/shop-cache/schema.config.ts
export default defineConfig({ name: "shop-cache", kind: SchemaKind.MemoryStore, outputs: { types: { [TargetLanguage.Go]: { enabled: true } } } });

// schemas/services/shop-api/schema.config.ts
export default defineConfig({ name: "shop-api", kind: SchemaKind.API, memoryStores: [ShopCache], rateLimitStore: ShopCache, ... });
```

The store never holds a fact, the code works without it, and it is no job
queue. A disabled or unreachable store refuses every call at once, the
caller takes the path it had before the store existed, and readiness
never waits for it.

- **Kind.** A MemoryStore schema declares only channels and keys:
  `@channel` or `@key` from `@superschematic/memory-store` on an abstract
  class, which no type library emits. The class's fields, in order, are
  the declaration's parts, each a required scalar whose wire form is a
  string, an integer, a boolean or an enum value
  (`ir.MemoryStorePart.Format`). A channel's `payload` is an object type
  of a dependency of the store's schema, never `@strictJSON`; one without
  is a signal. A key is a `counter` or a `claim` and sets exactly one of
  `ttlSeconds` and `maxTtlSeconds`, 1 to 604800, or a `set` (#1036),
  which sets `ttlSeconds`, each member's TTL from the add that wrote it,
  and `maxMembers`, the most members it holds, 1 to 1024
  (`ir.MemoryStoreSetMaxMembers`), and no `maxTtlSeconds`. A set holds
  members that each expire, for presence such as who has a page open, and
  no value: D75 leaves get and set of a value out. The IR records them as
  `Schema.MemoryStoreDeclarations`, sorted by name, and the core adds the
  reserved `rate-limit` counter to every store: parts `service`,
  `operation`, `window` and `client`, `maxTtlSeconds` 86405. On an API,
  `memoryStores` is `Schema.MemoryStores`, the `rateLimitStore` among
  them, and `rateLimitStore` is `Schema.RateLimitStore`. The outputs are
  `types` per language (`go`, `typescript`, `rust`); any other output key
  is refused.
- **Names.** A declaration's name is its class's in kebab case, or the
  decorator's `name`. A name and each part's value at run time is one
  segment: 1 to 128 bytes, without `:`, `*`, `?`, `[`, `]`, `@`, `\` or a
  control character, refused and never escaped. A full name is
  `<store>:<declaration>:<part>...`, and `<store>@<member>:...` in a
  member of a parameterized environment. A part's wire string is the
  value's string in the API's JSON: a UUID's compact base62 form, an
  integer in base 10, `true` or `false`, an enum's wire value.
  `runtime/http/testdata/memorystore_parity.json` holds the rule's
  vectors.
- **Build.** A MemoryStore builds before each API that lists it, since the
  API's server imports its definitions. Its build writes, per language its
  outputs name, a package of definitions under `types/<language>/<store>`:
  Go's module is the service's types module, package `shopcache`, Go
  `shopcache.ProductChanged.For(id)`; TypeScript's is the service's types
  package, `productChanged.for(id)`; Rust's the service's types crate,
  `PRODUCT_CHANGED.for_(&id)`. A key with `maxTtlSeconds` has `ForTTL`,
  `forTTL` or `for_ttl`, which refuses a TTL above the maximum. A set's
  `For` returns the runtime's `MemberSet`. A
  channel's decoder keeps only the members its payload declares, at every
  depth. Beside them, `memorystore/<store>/inventory.json` lists each
  declaration's symbol, kind, name pattern, parts, payload or signal, TTL,
  a set's `maxMembers` and owning file. An API's implementation depends on the definitions of
  each store it lists: Go's server module requires them, and the scaffold
  of a TypeScript implementation's `package.json` and of a Rust one's
  `Cargo.toml` names them, so `import { productChanged } from
  '@schemas/shop-cache-types'` and `use schemas_shop_cache_types::PRODUCT_CHANGED`
  need no edit to a manifest.
- **Deployable.** Each MemoryStore service an API of the stack lists is a
  deployable of kind `memoryStore`, named after its service, which a
  settings element names by its handle: `{ of: ShopCache, enabled?,
  platform? }` and the target's `memoryStore` settings. It takes no `env`
  and is never exposed, and its resources land in the infrastructure
  step. Each server, job, worker and deriver of an API that lists it gets
  a `memoryStore` edge to it; a server's stores are the union of its
  APIs' (`ResolvedDeployable.MemoryStores`).
- **Turned off.** `settings: [{ of: ShopCache, enabled: false }]` takes
  the store out of the environment's deployables before any is placed:
  no platform, no resource, no edge and no field, so each workload opens
  it disabled. `environment.json` lists it under `disabled`, with its
  name, kind, services and the environment that turned it off. A store
  that is off and names a platform or settings is refused. A target with
  no memoryStore platform refuses a store that is on, and its refusal
  names `enabled: false`.
- **Derived value.** A memoryStore edge derives an
  `ir.MemoryStoreConnection`: `store`, `url` (`redis://` or `rediss://`),
  `ca` with `rediss://` only, `auth` (`iam`, which needs `rediss://`, or
  `none`) and `member`. It holds no credential. The field is
  `{SERVICE}_MEMORY_STORE` (`[derived_fields] memory_store`), one variable
  per member, `SHOP_CACHE_MEMORY_STORE_STORE`, `_URL`, `_CA`, `_AUTH` and
  `_MEMBER`, as every derived field's (section 3.4). None set is a
  disabled store. Go's `stackconfig.LoadMemoryStore`, TypeScript's
  `loadMemoryStore` and Rust's `stackconfig::load_memory_store` read it,
  held to one encoding by `stackconfig_parity.json`; each refuses a URL
  that holds a user or a password, and a field that is set and malformed
  fails the config's load.
- **Code.** `Deps` gains a field per listed store: Go's
  `memorystore.Store` (`runtime/http/go/memorystore`), TypeScript's
  `MemoryStore`, Rust's `Arc<dyn MemoryStore>`. The store has `Name`,
  `Available`, `Publish`, `Subscribe`, `Increment`, `Count`, `Claim`,
  `Delete`, a set's `Add`, `Remove` and `Members`, and `Close`, each by a
  `Ref` the definitions build. While it is
  unavailable each call returns `ErrUnavailable`
  (`MemoryStoreUnavailableError`, `MemoryStoreError::Unavailable`) at
  once, except a subscribe, which is held until the store reconnects;
  only a disabled or closed store refuses it. Each runtime has `Disabled` and an in-process store for tests.
- **Redis.** Each generated entrypoint opens each store once, hands it to
  every API that lists it, and closes it on shutdown; a field that is
  unset, or that the client cannot use, opens a disabled store after one
  log line. Only a workload whose APIs list a store links a client:
  go-redis in the `memorystores.go` the build writes beside `main.go`,
  `@redis/client` from the TypeScript runtime's `./redis` entry, and the
  Rust runtime's `memorystore-redis` feature over the `redis` crate. Open
  never fails for a server that is down: it pings once within a second,
  then pings every 2 seconds while up and backs off from 100 ms to 5
  seconds, jittered, while down. A call has 500 ms and one retry. The
  client sends no `CLIENT` command and asks for no maintenance
  notifications. `rediss://` is TLS 1.2 or later against the field's CA;
  `auth: iam` sends an access token for the workload's account from the
  metadata server as the password of user `default` on each new
  connection. A process holds one subscriber connection per store, whose
  one subscription per channel wakes every local handler. A message over
  64 KiB is refused before it is sent, and no log line holds a URL, a
  token or a part. `Increment` is `INCR` and `PEXPIRE <ttl> NX` in one
  transaction, `Count` a `GET`, `Claim` `SET <name> <token> PX <ttl> NX
  GET`, true when nothing was there or the token read back is the call's
  own, and `Delete` a `DEL`.
- **Sets.** A set's member is one segment, refused and never escaped. A
  member lives the set's TTL from the add that wrote it, and an add renews
  it. `Members` answers the members whose expiry is after now, in the byte
  order of their UTF-8, at most `maxMembers`. An add first drops the
  members whose expiry has passed, then, while the set holds more than
  `maxMembers`, the member that expires soonest, of those the lowest in
  byte order. On Redis a set is a sorted set under the key's name, each
  member scored by its expiry in Unix milliseconds on the caller's clock,
  since the server has no expiry per member and the store runs no script:
  `Add` is `ZREMRANGEBYSCORE <name> -inf <now>`, `ZADD <name> <expiry>
  <member>`, `ZREMRANGEBYRANK <name> 0 -(maxMembers+1)` and `PEXPIRE <name>
  <ttl>` in one transaction, `Members` is `ZRANGE <name> +inf (<now>
  BYSCORE REV LIMIT 0 <maxMembers>`, sorted by the caller, and `Remove` is
  `ZREM`. Replicas' clocks agree to well within the TTL. The in-process
  store and the Durable Object on cloudflare follow the same rule, and the
  metrics count `add`, `remove` and `members` by declaration alone.
  `memorystore_parity.json`'s `sets` hold the rule's vectors.
- **Rate limit.** An API whose config names a `rateLimitStore` counts
  each `@rateLimit` route there, by httprate's sliding window in every
  language: allowed when `round(estimate) + 1 <= limit`, then an
  increment of the current window's counter with a TTL of two windows and
  five seconds; refused with `Retry-After` the window's length. The client
  part is the hex SHA-256 of the limiter's client key. While the store is
  unavailable, or a call fails, the route counts in process. Go runs the
  runtime's own limiter, which holds no lock across its calls to the
  store, and httprate's in-process limiter when it falls back.
- **Local.** `stack dev` runs one Valkey container per environment and
  checkout, with no persistence and no TLS (section 8.3).
- **gcp.** A store is a Memorystore for Valkey instance on
  `gcp.memorystore`, reached over Private Service Connect as the
  workload's own account (section 7.2). A member of a parameterized
  environment shares its parent's instance; its names carry its own name,
  and its destroy deletes nothing.
- **cloudflare.** The target has no memoryStore platform, so it refuses a
  store that is on (section 18.15).


## 9. End-user auth and service auth

These are two concepts, with separate credentials, context values and
checks. D37 records the decisions in this section.

### 9.1 End-user auth

End-user auth is what exists today: the auth providers of section 8 of
`docs/extension-model.md`, the `Authorization` header, the end-user
principal and `@requirePermission`. It answers who the person is, and this
model leaves it unchanged. Permissions belong to end users only; no service
holds one (section 9.7).

### 9.2 Service auth

Service auth answers which deployable is calling, at two layers:

- **Admission, at the platform.** Only a caller with an edge reaches the
  callee at all. Connectors derive this from edges: `roles/run.invoker` on
  Cloud Run, a NetworkPolicy on Kubernetes, a service binding on Workers.
  An exposed server admits every caller at this layer, since browsers call
  it.
- **Identity, in the application.** The callee knows the calling deployable
  as a `ServiceCaller`, separate from the end-user principal. The HTTP
  runtimes' `ServiceAuthenticator` establishes it (section 9.5), and it
  verifies the credential's signature on every platform, whether or not the
  platform admitted the call.

The service credential is a short-lived JWT on every v1 platform, so one
verifier in each runtime reads all of them. It knows JWTs and keys, not
clouds; what is specific to a platform is data the connector writes into
the callee's callers field (below).

| Platform | The caller sends | Lifetime | The callee checks |
| --- | --- | --- | --- |
| Cloud Run | a Google ID token, from the metadata server in its full format, whose audience is the callee's custom audience: its full resource name, `//run.googleapis.com/projects/<project>/locations/<region>/services/<service>`, which the callee's service lists | 1 hour; fetched again 5 minutes before it expires | RS256 against Google's keys; `iss` `https://accounts.google.com` or `accounts.google.com`; `aud`; `exp`; the caller's service account by its email in `email` |
| Kubernetes | a projected service account token whose audience is the callee, read from the file the kubelet keeps current | 10 minutes, the shortest Kubernetes allows; the kubelet replaces it at 80% of that, and the caller reads the file again each minute | the signature against the issuer's keys; `iss`; `aud`; `exp`; the caller's service account in `sub` |
| local, and the generic connector (section 6.2) | a token the caller signs with the edge's Ed25519 key | 5 minutes | the signature against the edge's public keys; `iss`; `aud`; `exp` |

**The callers field.** The callee's config holds, for each API it serves
with a service clause, a callers field: `<API>_CALLERS` (`SHOP_API_CALLERS`),
the API's name in upper snake case and `_CALLERS`, which begins with no
other derived field's name, so a server that serves an API and calls it
holds both. Its value, `ir.ServiceAuth` in `ir/service_auth.go`, lists the
issuers the API's server accepts, each with:

- `issuer` and `issuerAliases`, the `iss` values it writes;
- `audience`, which the token's `aud` must hold, and `algorithms`;
- `jwksUrl`, where its keys are, with the optional `jwksBearerTokenFile`
  and `jwksCaFile` its fetch reads (section 21.4), or `keys`, each a public
  JWK's JSON or a reference to an output that holds one;
- `subjectClaim`, the claim that names the caller, `sub` when unset, and
  `maxLifetimeSeconds`, the longest a token may live;
- `callers`: each a `subject`, the claim's value, the `deployable` it is,
  and the APIs that deployable `serves`, which a route's `from` is checked
  against.

An identity the field does not list is no caller, whatever signed its
token. The value is the runtimes' `serviceauth` config, with two changes:
the callers are a list, since a subject may be a reference, rather than a
map keyed by subject; and a key is its JWK's JSON, since it may be an
output.

The connector of each http edge between two servers gives the callee an
issuer that lists the edge's caller alone (`Connected.Callee`). Resolution
checks it against the contract (`ir.CheckServiceAuthIssuer`), with the
edge's caller as its deployable and that caller's APIs as what it serves,
and refuses an edge to an API with a service clause whose connector gives
none (`lowering`). It merges the entries of the edges to an API by issuer:
two entries that name one issuer must agree on all but their callers. The
binding names the API (`callersOf`) and the edges it comes from. An API no
other server calls gets the field with no issuers, so its server starts
and refuses every service credential.

A connector says that an environment makes no call over its edge
(`Connected.Off`) when a setting of the target turns off the workload at
one end, as `disabled: true` does on `gke`. It gives no issuer then, and
the edge adds no caller to the field: with its only caller off, an API has
no issuers. A workload that is off here and runs elsewhere is a caller from
outside the stack.

**Callers from outside the stack (#1409).** Only a deployable of the
environment has edges, so a service of another stack or another cloud
project is declared on the server it calls, in its settings'
`externalCallers`: a `name`, the `issuer` and `subject` of its credential,
and optionally `to`, the API it calls, `audience`, and `serves`, the APIs it
counts as a server of. Google's issuer needs no more; another names its
`jwksUrl`, and may name `algorithms` and `subjectClaim`. An environment's
list merges over its parent's by name. Resolution adds each to the API's
callers field as one more entry, merged by issuer with the edges', as the
deployable `external:<name>`, and refuses one that no operation of the API
admits. With no `serves` it is a caller whose name no `from` holds, so it
reaches only the operations that name no `from`. Its audience is the
server platform's `ServiceAudience` unless it names one: on gcp the
service's full resource name, as an edge's caller's is. The binding lists
them (`externalCallers`), and so does a plan. On gcp a Google caller of an
internal server is also granted `roles/run.invoker` on it; its ingress
still takes internal traffic alone, so a caller in another project's
network needs the server exposed. The embedded target, whose callers' keys
the process makes as it starts, refuses them.

**Calls to an API outside the stack.** The other half is the calling
stack's. An environment's `uses` names an API another stack serves, by that
stack and environment or by a `url`, and each deployable that calls the API
gets an edge to it, whose connector `environment.json` names `external`.
No connector joins the two, since the callee is no deployable here: the
core composes the edge's `ServiceEndpoint` from the entry, and the caller's
platform gives its credential (`PlatformSpec.ExternalCredential`) for the
entry's `audience`. The platform must have an identity of its own for the
deployable, which the other stack can admit by name; a key pair, which an
edge hands to both sides, needs both sides in one graph. So:

- **gcp** gives every Cloud Run workload a Google ID token for the
  audience, `source: google-id-token`, as an edge inside the stack does.
  The subject is the workload's service account, and each server, job,
  worker, deriver and app has one of its own, so the callee's
  `externalCallers` name each that calls. The token always travels in
  `X-Serverless-Authorization` as well as `Service-Authorization`: whether
  the callee's invoker check is on is the other stack's to know, and the
  check admits the same token, whose audience is the callee's custom one.
- **gke** gives every workload the same credential, from the GKE metadata
  server. The subject is the Google service account the workload's
  Kubernetes one is bound to through Workload Identity, whose
  `roles/iam.workloadIdentityUser` holds the permission an ID token needs
  (`iam.serviceAccounts.getOpenIdToken`). It is an account of the
  workload's own, or the one its `existingGsaEmail` adopts, and workloads
  that adopt one account are one caller to the callee. An account of the
  workload's own has the id `<stack>-<workload>`, up to 24 of the 30
  characters Google allows. A longer name is shortened to 24 (D97): a
  prefix of it, a hyphen and seven hex digits of the SHA-256 of the whole.
  In a member of a parameterized environment the parameter's name and
  value follow, and a shortened name gives up the characters `-<parameter>`
  takes, so six are left for the value. A name of 24 or fewer stays whole
  as long as a value has one character left, and is shortened alike when
  it has none; parameters whose names leave too little to shorten are
  refused (`unrealizable`). The target's NetworkPolicies
  govern ingress alone, so the pod reaches the metadata server and the
  callee, until its settings list `egressRules`. Those must then admit
  DNS, the callee, and the metadata server: 169.254.169.252/32 on port
  988, and 169.254.169.254/32 on port 80 on a cluster with Dataplane V2.
  That server takes a few seconds to answer a new pod, and a call before
  then fails; the next one asks for the token again.
- **Every other platform**, the plain kubernetes target's among them,
  gives none, and resolution refuses the `audience` (`unrealizable`),
  naming the caller and its platform. It also refuses an `audience` on an
  entry only sites call: a browser sends no service credential.
- **An entry with no `audience`** sends no service credential, and a plan
  says so for each call (`externalCalls`). Nothing derives one from the
  other stack's name. Its audience is its platform's to give, which the
  caller's resolution does not see: the callee may be on a platform that
  has none, or be deployed from a build that exports none, and an output
  the other stack lacks fails the caller's deploy rather than its
  resolution. An API that reads no service credential needs none.

| Connector | Issuer | Keys | Audience | Caller |
| --- | --- | --- | --- | --- |
| local | the caller's deployable | the `publicJwk` outputs of the edge's two key slots' key pairs | the callee's deployable | the caller's deployable in `sub`; a token lives at most 300 seconds |
| gcp | `https://accounts.google.com`, alias `accounts.google.com` | `https://www.googleapis.com/oauth2/v3/certs` | the callee's custom audience | the caller's service account, `<service>@<project>.iam.gserviceaccount.com`, in `email` |
| generic (D63) | the caller's deployable | the `publicKeyPem` outputs of the edge's two key slots' key nodes, SubjectPublicKeyInfo PEMs (`pem`) | the callee's deployable | the caller's deployable in `sub`; a token lives at most 300 seconds |
| kubernetes (section 21) | the cluster's `serviceAccountIssuer` | the API server's `/openid/v1/jwks`, fetched with the pod's own token under the cluster's CA (`jwksBearerTokenFile`, `jwksCaFile`), or the environment's public `jwksUrl` | the callee's in-cluster address | `system:serviceaccount:<namespace>:<caller>` in `sub`; a token lives at most 600 seconds |

In environment variables the field follows section 3.4's encoding, with
two rules it adds: a list of objects is a variable that holds the list's
length, and each object's members follow the list's name and the
object's index; and a whole number is its decimal
(`SHOP_API_CALLERS_ISSUERS=1`, `SHOP_API_CALLERS_ISSUERS_0_AUDIENCE`,
`SHOP_API_CALLERS_ISSUERS_0_KEYS_0_JWK`). No issuers is
`SHOP_API_CALLERS_ISSUERS=0`. The Go runtime reads it with
`stackconfig.LoadCallers`, which refuses a variable under the field's name
that is no member, and the generated entrypoint builds the API's
`serviceauth.Verifier` from it (section 8.1).

Outside a stack, a deployment sets the field itself, so the API's
`values-schema.json`, in every server language, lists it: `<API>_ISSUERS`
as a property, each issuer's, key's and caller's member as a pattern
property under its index (`^SHOP_API_CALLERS_ISSUERS_(0|[1-9][0-9]*)_AUDIENCE$`),
each with the shape the readers take (a count with an optional sign, a
comma-separated list whose entries are not blank, the algorithms RS256,
ES256 and EdDSA, a member that must not be empty), and an
`x-superschematic.envVars` entry with `callersOf`, the API, `variables`
and `variablePatterns`. `additionalProperties` stays false, so a values
file that sets a member the readers do not know fails the schema as it
fails the server. A schema cannot say which indexes a count admits; the
readers refuse a member past its list's length. The API's other fields a
server reads beside its settings and edges, the CORS field and the
identity config field (D55, D50), are optional, with safe defaults when
unset, and are not listed yet.

Every Cloud Run service lists its full resource name as a custom
audience, and a caller asks the metadata server for a token for it. The
service's `run.app` URL is an output of the service, which its own
callers field cannot reference without the service depending on itself;
the resource name is composed from names, so the caller's credential and
the callee's field both hold it. The caller asks for `format=full`, as
Google's client libraries do: the callee knows it by the `email` claim,
and that is the format Google documents with one. On a VM and on GKE the
full format also names the project, the zone and the instance the caller
runs on, which the callee then sees.

The Kubernetes platform reads the issuer's keys from the API server's
`/openid/v1/jwks`, which default RBAC lets any service account read, with
the server's own token, trusting the cluster's CA for that fetch alone:
an issuer's `jwksBearerTokenFile` and `jwksCaFile` name the two files
the kubelet mounts in every pod (section 21.4).

**Headers.** The credential travels in `Service-Authorization: Bearer
<token>` on every platform, and the `ServiceAuthenticator` reads only that
header. `Authorization` stays the end user's. On Cloud Run the caller also
sends the same token in `X-Serverless-Authorization` to a callee whose
invoker check is on, which is every server that is not exposed:

- Cloud Run admits a call by the ID token in `X-Serverless-Authorization`
  when the header is present, and in `Authorization` otherwise. The
  platform header is what lets an internal server take the end user's
  `Authorization` at all.
- Cloud Run removes that token's signature before the request reaches the
  container, so the application cannot verify that copy. It verifies the
  copy in `Service-Authorization` instead.
- An exposed server's invoker check is off, because browsers call it. There
  Cloud Run checks nothing, and its documentation does not say what it does
  to `X-Serverless-Authorization`, so callers of the stack do not send it
  and the application ignores it. A caller of an API outside the stack
  cannot tell, so it sends both.

So the application verifies again on Cloud Run: on an internal server it
checks what the platform already checked, at the cost of one header; on an
exposed one it is the only check.

The generic connector's token:

- is a compact JWS with the header `{"alg": "EdDSA", "kid": <the key's
  RFC 7638 thumbprint>, "typ": "JWT"}`. RFC 9864 renames the algorithm
  `Ed25519`, which the Go and Rust JWT libraries do not read yet, so the
  caller writes `EdDSA` and the callee accepts both;
- carries `iss` and `sub`, the caller's deployable name in the
  environment; `aud`, the callee's; `iat`; `exp`, 5 minutes after `iat`;
  and `jti`, for logs;
- is accepted when its `kid` is one of the edge's keys, the key belongs to
  the deployable `iss` names, `aud` is the callee, and `exp` is in the
  future and at most 5 minutes after `iat`, with 60 seconds of leeway for
  clocks. The caller signs a new token when the one it holds has less than
  a minute left.

The key's formats (D63): the local target's key pair is a JWK, whose
`kid` is its thumbprint, and the generic connector's key node, a Pulumi
`tls` PrivateKey, is PEM, the private key PKCS#8 and the public key
SubjectPublicKeyInfo (RFC 8410). Each runtime's signed-token source takes
the private JWK's JSON or the PKCS#8 PEM (Go `serviceauth.SignedToken`,
TypeScript `signedTokenSource`, Rust `SignedKeySource::from_key`), and its
callers reader takes a key's `jwk`, or its `pem`, which it reads as an
Ed25519 JWK (`serviceauth.PublicJWKFromPEM`, `ed25519PublicJwkFromPem`,
`ed25519_public_jwk_from_pem`). A PEM's `kid` is its key's RFC 7638
thumbprint, which both sides compute from the key, so no `kid` travels in
the graph. Only an Ed25519 key's RFC 8410 encodings are read, one PEM
block with nothing but whitespace around it; the `signing` section of the
parity vectors (section 9.8) holds the three runtimes to one token.

Each edge has two key slots, a and b. Each slot is replaced every 180
days, the two offset by 90 days, by a `Rotating` node of the `time`
provider in the resource graph (`generic.KeySlots`); the period is the
connector's constant, `generic.RotationDays`. The callee accepts both
public keys and the caller signs with the younger private key. Callees
deploy before callers (section 5.3), so a callee holds a new public key
before any caller signs with it. A key pair is a credential the platform
generates, not a secret a person enters (section 4.2): the private key goes
into the caller's secret store, the public key into the callee's config.

- **The offset.** a's Rotating node rotates every 180 days from when it
  is made. b's takes as its base timestamp a's rotation time and rotates
  90 days after it, so its first key lasts until half a period after a's.
  b's node ignores later changes of its base (`ir.Resource.IgnoreChanges`),
  so a's rotation does not replace it; when its own time passes it is
  made again from a's rotation time then, so from then on each slot
  rotates every 180 days, 90 days after the other.
- **The replacement.** A key node is replaced whenever its slot's
  `rotationRfc3339` changes (`ir.Resource.ReplacedBy`, the Pulumi option
  `replacementTrigger`). The `time` provider notices that a Rotating node's
  time has passed only when it reads the node, so the pulumi provisioner
  refreshes the rotation nodes of a step (`ir.Resource.Expires`) before
  the step's `up`, which then makes an expired one again, and its key.
- **The younger.** The caller's credential holds both private keys, each
  with the time its slot next rotates (`ir.ServiceCredentialSlots`,
  `<field>_CREDENTIAL_SLOTS_A_KEY`, `_SLOTS_A_ROTATES` and the same for
  B). The HTTP runtimes' readers (Go `stackconfig.LoadService`, TypeScript
  `loadService`, Rust `load_service`) sign with the key of the slot that
  rotates later, a's on a tie: the key that is not the next to go. A time
  is RFC 3339 in UTC and whole seconds, as the `time` provider writes it,
  so the readers compare two as strings. A single `key` stays a credential
  of its own, for a deployment outside a stack and the loopback key.
- **A late deploy.** A stack that deploys less often than every 90 days
  may find both slots expired in one deploy, which replaces both keys:
  calls fail between the callee's rollout and the caller's, as the caller
  still signs with a key the callee no longer holds.

The local target rotates its key pairs itself: each slot's key pair is a
`local:serviceauth/keyPair:KeyPair` with its `slot`, its `rotationDays`
and, for b, `firstRotationDays` 90, and the provisioner keeps, beside each
key's JWK in the state directory, the time it rotates. Applying the
environment's infrastructure makes a missing key pair, and a key pair whose
time has passed again, a period from then; the key pair's `rotates`
output is that time.

The `local` target uses the same tokens. `stack dev` generates a key pair
per key slot of each edge into the gitignored state directory, and the
callee's callers field references both public keys, so a local stack runs
the code path a deployed one does.

**A call within one server.** When an API's implementation calls another
API the same server serves, the call goes through the callee's SDK client
to the server's own loopback address, and the connector gives it no
credential: no edge between two deployables carries it, and the callee's
callers field lists no entry for it. So the server makes its own. The
generated Go, TypeScript and Rust entrypoints of such a server, one with a
client of an API it serves whose operations have a service clause:

- generate an Ed25519 key pair when the server starts, which only its
  process holds: Go `serviceauth.NewLoopback`, TypeScript
  `loopbackServiceAuth`, Rust `Loopback::generate`;
- have each such client sign the generic connector's token with it (the
  same header and claims, five minutes long, signed again with a minute
  left), whose `iss`, `sub` and `aud` are the server's deployable, and send
  it in `Service-Authorization` when the endpoint carries no credential of
  its own and its URL is a loopback URL: `127.0.0.0/8`, `[::1]` or
  `localhost`, read literally by one rule in the three runtimes;
- add the key to the callers field of each API the server serves with a
  service clause, as one more issuer, before the standard authenticator is
  built from it: the server's deployable as issuer and audience, the key's
  public half, EdDSA, 300 seconds at most, and one caller, the server
  itself, serving every API it serves (`Accept`, `accept`, `accept`). A
  field that already names an issuer, or an alias, of the server's name is
  refused at start, since no connector writes one.

On Cloudflare Workers such a call stays in process (section 18.2): its
endpoint is the Worker's address, not a loopback URL, and its transport
is the isolate's own app, so there the client sends the loopback
credential whenever its endpoint carries none, and `fetch.ts` generates
the key within the isolate's build (D64, amended).

So the caller of such a call is the server, as a caller on another server
is that server, and a `from` that lists any API the server serves admits
it, which is the rule resolution's check applies (section 9.3). The
verifier is the one every issuer goes through, so expiry, the audience,
the `kid` and the signature are checked as for an edge's token, and the
`loopback` section of the parity vectors (section 9.8) holds the issuer,
the token and the URL rule to one answer in the three runtimes.

Nothing outside the process can sign as the server: the private key is
never written, logged or configured, and a token that names the server
with another key, or the key's `kid` with another signature, is 401
`service_unauthorized`. A key lives as long as its process, so a token an
earlier process or another instance of the server signed does not verify
either: the call goes to the instance that signed it, on loopback. The
token is a bearer token for its five minutes, which is why it goes only to
a loopback URL: an endpoint that names another host, which may not be
this process, gets no credential, as before. A call from an API to an API
on another server is unchanged, with the edge's credential, and a job or a
worker, a deployable of its own, calls its API's server with its edge's.
A Workers server builds its key the same way, since the runtime's key and
signing use WebCrypto alone.

Not taken:

- Trusting the claims Cloud Run passes on in `X-Serverless-Authorization`.
  It saves a header, but every runtime would carry a mode that accepts a
  JWT without its signature, which is safe only while the invoker check
  stays on. Google does not document the header's handling with the check
  off, and one report says the signature is removed there too, unchecked.
- `X-Serverless-Authorization` as the service header everywhere, which an
  exposed Cloud Run server cannot verify.
- A verifier per platform in each runtime, linking a cloud's client
  library: D6 keeps the runtimes provider-neutral, and three runtimes would
  each need every cloud.
- The Kubernetes TokenReview API. It notices a token whose pod was deleted
  before the token expires, but it calls the API server per request and
  needs a Kubernetes client in each runtime. A 10-minute token bounds the
  same window offline.
- Mutual TLS, which Cloud Run does not pass to the container.
- HTTP message signatures (RFC 9421) over the method, path and body
  digest. They stop a token being replayed on another request within its
  lifetime, but every runtime and SDK would have to agree on the body's
  digest, and Google's and Kubernetes' tokens are bearer tokens anyway.
- ES256 for the generic connector's key, which WebCrypto supported first,
  but whose signatures are not deterministic, so the parity vectors could
  not be regenerated byte for byte. Every runtime the servers target verifies Ed25519 now: Go, Rust's
  `jsonwebtoken`, and WebCrypto in Node.js 22.13, Bun and Workers.
- No service auth locally, or a header that names the caller unsigned. It
  leaves a code path only production runs, and a mode that could ship.
- One callers field per server, the union over its inbound edges. Without
  `from`, a route lists every server with a `calls` edge to its API, and a
  server whose edge reaches one API of the callee would pass a route of
  another.
- For a call within one server: leaving such calls out of the service
  step, or out of a route's clause, which would admit anything that
  reaches the server on loopback as any API it serves, a sidecar or a
  forwarded port included. Running the callee in process, skipping HTTP:
  only the Rust crate has an in-process path (D43), and it applies the
  end-user step alone, while the Go and TypeScript SDK clients a server's
  `Deps` holds are HTTP clients. A key per environment, which a connector
  would generate and the secret store hold, for a credential no other
  process needs. A token naming the calling API rather than the server:
  `from` names servers by the APIs they serve, so it would refuse a call
  between two APIs of one server that the same call between two servers
  passes, and that resolution's check passes, and an implementation's
  APIs share one process, which is no boundary between them. A credential
  source the connector names in the endpoint, which a hand-set endpoint
  could point at another host.
- The callee's `run.app` URL as the audience on Cloud Run, an output of
  the callee's own service.
- The caller's unique id in `sub` on Cloud Run, which D37 first chose. It
  is an output of the caller's account node, which every callee's config
  would reference; the email is a name resolution composes, and the
  account it names is the environment's own.
- The field as one JSON document in one variable, which section 3.4
  refuses for every derived field.

### 9.3 Schema surface

An operation says who may call it with two decorators beside the end-user
ones, registered for operations and operation sets like `@rateLimit`. An
operation's own declaration replaces its set's.

| Declared | Who may call |
| --- | --- |
| `@auth`, `@requirePermission` or `@requireOwnership` (the user clause, as today) | an end user who meets it, directly or forwarded by a service (section 9.4) |
| `@requireService(...)` | only a listed service. No end user is looked at |
| `@requireService(...)` and a user clause | only a listed service, forwarding an end user who meets the user clause |
| `@allowService(...)` and a user clause | an end user who meets the user clause, or a listed service with no end user |

```ts
// schemas/services/shop-api/src/stock.schema.ts
import { ShopOrders } from "@acme/shop-orders";

export class StockMutations {
  // Only the orders server, placing an order for a user who may.
  @rest(HttpMethod.POST, "stock/reservations")
  @requirePermission(["orders.create"])
  @requireService({ from: [ShopOrders] })
  reserveStock(input: ReserveStockInput): Reservation {
    throw new Error("schema declaration only");
  }

  // A user who may, or the orders server on its own.
  @rest(HttpMethod.POST, "stock/reservations/{id}/release")
  @requirePermission(["stock.write"])
  @allowService({ from: [ShopOrders] })
  releaseReservation(id: Identity.UUID): Reservation {
    throw new Error("schema declaration only");
  }

  // Any server with an edge to shop-api, and no end user.
  @rest(HttpMethod.POST, "stock/reindex")
  @requireService()
  reindexStock(): ReindexResult {
    throw new Error("schema declaration only");
  }
}
```

- **`from`** is a list of API service handles. A listed service is the
  server that serves that API in the stack. Without `from`, every server
  with a `calls` edge to the API is listed. `from` narrows the edges and
  never widens them: a listed service without an edge is not admitted by
  the platform. A handle in `from` is an identity, so it adds no
  build-order edge (section 12), and two APIs may name each other.
- When a listed service admits an `@allowService` operation, it stands in
  for the end user: the user clause is not checked and no end user is
  authenticated. A service that is not listed, or that forwards a user it
  wants checked, goes through the user clause.
- The TypeScript reader refuses, and the verify pass refuses in a schema
  authored as IR: `@allowService` without a user clause (an operation only
  services call is `@requireService`); either decorator with
  `@publicRoute`, `@webhook` or `@hmacVerified` on one operation (a third
  party holds no service credential), its set's included; a
  `@requireService` operation, its own clause or its set's, whose `@mcp`
  publishes a tool (no end user's agent can call it, so the record says
  so with `hidden`); and both on one operation or one set. An
  `@publicRoute` operation opens its route even in a set with a service
  clause.

The IR records each declaration where it is written, on
`FieldDef.ServiceCallers` and `OperationSet.ServiceCallers`, a
`ServiceCallers{Mode, From}` where `Mode` is `require` or `allow` and
`From` holds the API service names, as it records the middleware trio, so
the data forms round-trip. `ir.EffectiveServiceCallers(set, op)` gives the
rule that applies, and the generators read that through `EndpointInfo`,
as they read `RequiresAuth`.

Resolution adds a check to those of section 5.2. Every `calls` edge from a
server C to an API A must reach at least one operation of A that C may
invoke:

- an operation open to anyone;
- an `@allowService` operation that lists C;
- a `@requireService` operation that lists C, when it has no user clause or
  C can forward an end user;
- an operation with a user clause and no `@requireService`, when C can
  forward an end user.

C can forward an end user when an API it serves has an operation with a
user clause. So an edge fails when every operation of the callee lists
other services or needs an end user the caller does not have: "orders
calls shop-api, but no shop-api operation admits orders"
(`unreachable-edge`). A call between two APIs one server serves is checked
the same way, with C the server itself, which is the caller its loopback
credential names (section 9.2): what the check counts, the server admits. A handle in `from` that names a service the stack
does not deploy, or deploys without an edge, is not an error: an API is
written once and deployed in many stacks.

The OpenAPI document gains a `serviceAuth` security scheme, a bearer token
in the `Service-Authorization` header. OpenAPI's security list is an OR of
ANDs, so each row of the table above is one list: `[{bearerAuth}]`,
`[{serviceAuth}]`, `[{serviceAuth, bearerAuth}]` and
`[{bearerAuth}, {serviceAuth}]`. The tool manifest leaves out a
`@requireService` operation, which no end user's agent can call.

Not taken:

- One decorator with a mode argument, such as `@callers({ services,
  users: "or" | "and" })`. The pair reads as the rule it states, and each
  rule has one spelling.
- Narrowing in the stack, on `calls`, by operation name. It is a name in a
  string, and it puts the API's access rules in every stack that deploys
  it.
- Naming the calling deployable's class in `from`. A stack imports its
  APIs, so an API cannot import the stack's classes.

### 9.4 Delegation

A server that calls on behalf of a user forwards the user's
`Authorization`, unchanged, beside its own service credential. The callee
puts the service caller and the end user on the request context and checks
each against the operation's rule (section 9.3).

- **Forwarding is per call, from the request being served.** In Go, the
  generated entrypoint sets each client's end-user token hook to read the
  token of the request on the call's `context.Context`, so a handler that
  passes its context forwards. TypeScript and Rust have no context that
  every runtime carries across an `await`, so a call forwards when its
  options name the `RequestContext` it serves: `{ forward: ctx }` and
  `RequestOptions::forward(&ctx)`.
- **A client built for an edge holds no end-user token.** It has no static
  token and no refresh, since a server cannot refresh a user's session. A
  call with nothing to forward, from a background task say, carries the
  service credential alone.
- **The callee's end-user provider decides whether the forwarded token is
  good.** With the `session` provider it is when the callee's `authDb`
  holds the same Session table as the caller's, which is the case in a stack
  whose APIs share one auth database.
- **Token exchange belongs to the end-user provider, and v1 has none.** The
  core never mints, narrows or exchanges a user's token. A provider that
  wants narrower forwarded tokens would exchange them in the caller before
  the call, with the service credential as the actor token of RFC 8693; the
  core's part would be a hook on the forward option. Nothing needs it yet.

### 9.5 Runtime

Each HTTP runtime gains a `ServiceAuthenticator` and a `ServiceCaller`
beside the end-user `Authenticator` and principal:

| Runtime | Seam | The caller |
| --- | --- | --- |
| Go | `serviceauth.Authenticator`, `Authenticate(*http.Request) (*serviceauth.Caller, error)`, set on the router's `Config.ServiceAuthenticator` | `serviceauth.CallerFromContext(ctx)` |
| TypeScript | `ServiceAuthenticator`, `(ctx: RequestContext) => Promise<ServiceCaller \| null>`, a `buildRouter` option beside `authenticate` | `ctx.serviceCaller` |
| Rust | `ServiceAuthenticator`, `async fn authenticate(&self, &Parts) -> Result<Option<ServiceCaller>, ApiError>`, on `Implementations.service_authenticator` | `RequestContext.service_caller` |

A `ServiceCaller` has the calling deployable's name, the APIs it serves
(which `from` is checked against) and the credential's subject, for logs.
An authenticator returns no caller when the request carries no service
credential. It refuses a credential it cannot verify with 401, code
`service_unauthorized`, and a verified identity that is no caller of this
server with 403, code `service_forbidden`. A failure that is not the
caller's, such as keys it cannot fetch, answers 503. Each runtime ships one
implementation over the config of section 9.2, which the generated Go,
TypeScript and Rust entrypoints build from the API's callers field
(sections 8.1 and 8.6); a deployment with a credential that config
cannot express passes its own.

A route runs its steps in this order:

1. the `@hmacVerified` verifier (D26);
2. the rate limit, then the body limit (D29);
3. **the service step.** When the server has a service authenticator and
   the request carries a service credential, the authenticator verifies
   it, on every route. Then the route's service clause applies:
   `@requireService` refuses a missing caller with 401 and an unlisted one
   with 403, both with the service codes; `@allowService` with a listed
   caller skips step 4;
4. **the end-user step,** as today: authenticate the end user, then check
   the user clause with the permission matcher;
5. the rest of the route: Go's payload decryptor, the timeout and the
   handler.

The Go server authenticates the end user with the provider's
`AuthMiddleware` on its protected group, ahead of the route, and keeps
doing so for routes without a service clause, where the end user is
therefore authenticated before the service step. A route with a service
clause takes `AuthMiddleware` into its own chain at step 4 instead, so a
service that admits an `@allowService` route skips it.

When an operation has a service clause and the server has no service
authenticator, the Go server's `Config.Validate` refuses to start it, the
Rust crate does not compile, as D29 makes it for an end-user
authenticator, and the TypeScript router answers the route with 401, as it
does without `authenticate`. The TypeScript router takes a service
authenticator whether or not an operation has a clause, so its routes can
tell a delegated call from a direct one. The Go and Rust servers have the
service step only when an operation has a clause, and then on every
route, so their output for any other schema is unchanged.

End-user auth providers do not change. No auth snippet is added; a
provider never sees the service header and the service authenticator never
sees `Authorization`. The TypeScript `Principal` stops listing a service
identity among its subjects. D15 put service-to-service token verification
in each deployment's provider package; for services in a stack it is now
the runtime's.

### 9.6 SDKs

Each SDK's config gains a service credential source beside the end-user
auth config: a function from a `fresh` flag to a token (`serviceCredential`
in TypeScript, `ServiceCredential` in Go, `service_credential` in Rust and
Python), and the headers that carry it. The SDK sends the token on every
request, whether or not the API has an operation that needs a caller: in
`Service-Authorization`, and also in `X-Serverless-Authorization` when the
edge's config says the callee is a Cloud Run server whose invoker check is
on (section 9.2).

A 401 with the code `service_unauthorized` asks the source for a fresh
token once and retries. It never runs the end-user refresh, which today
runs on any 401, and an end-user 401 never asks the service source. Cloud
Run's own refusals carry no problem code, so they are end-user 401s to the
SDK, and a client built for an edge has no end-user refresh to run.

The runtimes ship a source for each row of section 9.2's table: a Google ID
token from the metadata server, a projected token read from its file, and
a token signed with an edge's key. Each caches its token and fetches or
signs a new one before expiry. The generated entrypoint builds one client
per `calls` edge, with the callee's URL and the source the edge's derived
config field names (section 3.4). Python has the config slot and no
sources, since no server is written in Python.

### 9.7 Permissions

Services hold no permissions. `@requirePermission` checks end users only,
and an operation admits a service through `@requireService` or
`@allowService`. A service's authority is its edge, declared once in
`calls` and narrowed per operation by `from`.

Not taken: permissions granted to services, in the stack or in the auth
database, and checked by `@requirePermission`. A grant restates the edge,
and lives where nothing checks it against `calls`. The provider's
permission matcher and role store know end users, not deployables. And a
service that holds an end user's permission is one principal standing in
for two, which D30 rejected.

### 9.8 Testing and parity

`runtime/http/testdata/serviceauth_parity.json` holds shared vectors, as
`runtime/schema/testdata/validation_parity.json` does for validation:

- the keys (RSA, P-256 and Ed25519, for tests only), the callee configs
  built from them, and tokens signed with them;
- per vector: the clock, the route's rule (service clause, `from`, user
  clause), the request's headers, and an end-user authenticator stub keyed
  by token;
- the expected status and code, the `ServiceCaller` and end user on the
  context, and whether the end-user authenticator ran;
- in `signing`, the signed-token source's vectors (D63): a key as a
  credential holds it, a private JWK's JSON or a PKCS#8 PEM, and the
  token's header, `kid` included, and claims but `jti`, which each runtime
  signs and verifies against the SubjectPublicKeyInfo PEM read as a JWK;
  and keys the source refuses, such as a P-256 key's PKCS#8;
- in `loopback`, a server's loopback key built from a fixed seed (section
  9.2): the issuer it adds to a callers field, the token it signs, the
  verdicts on that token at the clock's limits and on tokens another key
  signed under the server's name, the fields the issuer cannot be added
  to, and which URLs the credential goes to.

The cases cover each row of section 9.3's table; expiry, a token not yet
valid, the wrong audience and the wrong issuer; an unknown `kid`, `alg:
none` and an RS256 key used as an HS256 secret; an identity no config
lists; a caller left out of `from`; both credentials invalid on a route
with a service clause; a forwarded user on each rule; and a service
credential on a route with no service clause.

A Go test writes the file with `-update`, as `TestRuntimeParityCorpus`
writes the validation corpus. Go, TypeScript and Rust each read it in the
runtime's own tests and run their gate with a fixed clock and a stub key
endpoint. Rust's envelope differs from the RFC 9457 body of Go and
TypeScript (D29), so the vectors compare status and code, not bodies.

The generator tests compile a fixture API with each rule in all three
servers and run requests through it, as D26's and D29's do: the order
against the verifier and the rate limit, the codes, and a schema without
the decorators unchanged byte for byte. The SDK tests check the retry: one
fresh service token on `service_unauthorized`, and the end-user refresh
left alone.

The callers field has its own tests:

- `ir` checks the contract and its variables, and the resolver's tests
  check the merge by issuer, an API no server calls, a call within one
  server, the collisions, and each way a connector's entry can break the
  contract;
- the local and gcp targets' goldens resolve the shop with an
  `@requireService` and an `@allowService` operation on shop-api, which
  Orders calls (`stacktest.RequireServiceShop` and `AllowServiceShop`);
- `stackconfig.LoadCallers` reads the variables into a verifier config
  that admits a token signed with the edge's key, and servergen's golden
  and compiled tests cover `serviceauth.go`;
- envgen's `TestTheCallersFieldsSchemaIsWhatTheReadersRead` holds
  `values-schema.json`'s listing of the field to what the readers take in
  `stackconfig_parity.json` and to what `ir.DerivedVariables` writes, and
  servergen's `TestAServiceClauseAdmitsItsCallers` starts shop-api from a
  values file written by hand and checked against it, outside a stack;
- each language's servergen serve test runs a server of two APIs, one
  calling the other's operation that only a service may call, at the
  loopback URL a connector derives, through a proxy that keeps the token:
  the call is admitted as the server; from outside, no credential and a
  token signed with another key, current or expired, are 401; and the
  call's token is 401 at a second process of the same server
  (`TestAServerCallsAnAPIItServesWithItsLoopbackKey`, and the merged
  servers of `TestTypeScriptEntrypointCompilesAndServes` and
  `TestRustEntrypointCompilesAndServes`);
- `cli`'s `TestStackDevVerifiesServiceCallers` runs three Go servers with
  `stack dev`: the caller's call is admitted with its end user forwarded,
  a request with no credential, from a server with no edge, or for
  another audience is 401 `service_unauthorized`, and a caller the
  route's `from` leaves out is 403 `service_forbidden`.

### 9.9 Open

- A deployable that serves no API has no handle to put in `from`, and may
  call only operations whose `from` is empty. A job is not one: it serves
  its API in a callee's callers field, so `from` names it by its API
  (section 8.7, D52). A worker is not one either: it follows the same
  rule (section 8.8, D53).
- A credential the callee config cannot express, such as a service mesh's
  mTLS identity in `X-Forwarded-Client-Cert`. A deployment can pass its
  own service authenticator today; a platform kind of credential can come
  with the first platform that needs it (#635).
- Workers service bindings, settled by D64: a service binding admits a
  caller, and Workers callers sign key-pair tokens like the generic
  connector's (section 18.10). No runtime reads `ctx.props`.
- The cluster's certificate authority, settled since (#634): a
  Kubernetes API server serves its keys over TLS signed by the cluster's
  own CA, and the callers field names the CA bundle the kubelet mounts in
  every pod, `jwksCaFile`, which each runtime's default key fetch trusts
  in place of the system's roots for that issuer alone, read again at each
  fetch (section 21.4).
- A call between two APIs one server serves, settled since: it carries a
  token the server signs with a loopback key only its process holds, which
  the server's own authenticator accepts as the server (section 9.2).
- The callers field of a server outside a stack, settled since:
  `values-schema.json` lists its variables and their shapes (section 9.2).
  The CORS and identity config fields, which a server reads too but
  which default safely when unset, are not listed; listing them is open.

## 10. Validation and simulation

Each level runs the same static schemas through one more step:

| Level | Needs | Catches |
| --- | --- | --- |
| 1. resolve | nothing | config fields with no binding, kind mismatches, dangling edges, unrealizable placements, policy rules |
| 2. render and compile | Go | the entrypoints and the rendered program build against their runtimes |
| 3. graph checks | nothing | properties against the pinned provider schemas; resource rules such as least-privilege IAM and nothing public unless exposed |
| 4. local stack | Docker | real servers and Postgres with migrations applied; end-to-end tests through the SDKs |
| 5. migration plan | nothing (the baseline comes from the manifest) | the SQL plan and its hazards |
| 6. cloud preview | the read-only `planner` account | the exact resource diff for an environment |
| 7. parameterized environment | the `deployer` account | the real thing, per pull request |

Levels 1 to 5 need no cloud credentials. Checked-in golden copies of each
`environment.json` make a wiring change readable in review: "this pull
request adds an edge and grants `run.invoker`".

## 11. Deploys and CI

### 11.1 Commands

The core adds a `stack` command group: `init`, `bootstrap`, `secrets set`,
`dev`, `prepare`, `plan`, `build`, `deploy`, `destroy`, `outputs`, `run`,
`queue` and `unlock`. Targets and provisioners plug into it; they add no commands of
their own. `stack dev` runs a local environment (section 8.3), `stack run`
runs a job once on demand, locally or in the cloud (section 8.7), and
`stack queue` lists, retries and drops a queue's dead messages, locally,
on gcp or on cloudflare (section 8.8), in `cli/stack_queue.go`.

`stack init [<services-root>]` starts a stack in a tree that already has
API services (D59), in `cli/stack_init.go` over `internal/stackinit`. It
writes files and nothing else: no bootstrap, no build, no deploy.

- **The service.** A Stack service at `<services-root>/<name>`: a
  `package.json` naming it when its siblings have one, a `tsconfig.json`
  extending the base an API's does, `schema.config.ts`, and
  `src/stack.schema.ts`, which the TypeScript writer writes from the
  declarations, so it follows the authoring package. The schema imports
  each service's sentinel from its package (`import { ShopApi } from
  "@acme/shop-api"`), which init writes first, as a build does. The name
  is `--name`, else the first word the deployed services' names share and
  `-stack` (`shop-api` and `shop-orders` give `shop-stack`), else the
  naming file's `npm_scope`, else the project's directory.
- **`@stack`.** `deploy` lists every API and every Site service of the
  tree; the DB and Bucket services they reach come with them, as
  resolution reaches them. `expose` lists each API an end user or a third
  party calls, one with an operation whose service clause, its own or its
  set's, is none or `@allowService` (section 9.3), and each API a site
  calls, which D55 requires. An API whose every operation is
  `@requireService`, or that has none, is internal. `--expose` names the
  list in its place, or `none`.
- **The environments.** `Dev` on the local target. Given a Google Cloud
  project and region (`--gcp-project`, `--region`), one on gcp,
  `Staging` unless `--environment` names it, and `src/gcp-target.ts`,
  which augments `Targets` (section 4.3) with the types init reads from
  the JSON Schemas the gcp target and its platforms register. A binary
  that does not link gcp, the core alone, refuses one.
- **CI.** `--ci github` sets `outputs.ci` to `{ github: {} }` (section
  11.3).
- **The ignore rules.** In the `.gitignore` that covers the schemas root,
  the nearest at or above it in its repository, else a new one there,
  anchored to the schemas root: `dist/*` and `!dist/bun.lock` (section
  8.6, D51), and `.superschematic/` (section 8.3). A rule on the output
  root itself becomes the rule on its contents in place; where git still
  ignores the lockfile, because a broader rule ignores the directory,
  init takes the directory back (`!dist/`) after it. A rule already there
  is not added again.

Every value is a flag. At a terminal init asks for each one no flag
gives, with the tree's defaults and gcloud's configured `project` and
`run/region` or `compute/region`, read with no stdin and a deadline, and
not at all without gcloud. Without a terminal a missing value is an
error; only the name is needed, and it has a default, so `stack init`
alone writes `Dev` alone. It refuses a tree with no API service, and a
tree with a Stack service unless `--force` is given, which replaces the
stack of that name, its config and `src`, or writes another beside it.
Last, it loads the stack and resolves each environment as the `stack`
generator does, reports what does not resolve yet, such as a required
config field no setting binds, and prints the next commands, `stack dev
--environment Dev` and, for a gcp environment, `stack bootstrap
<environment>`, each with the stack's directory when the stack commands
would not find it on their own.

Each cloud command opens the Stack service as `stack dev` does: the one
`--stack` names, else the working directory when it is one, else the one
under `./schemas/services`. Unlike `stack dev`, which builds the stack
and reads the `environment.json` the build writes, it resolves the
environment as the `stack` generator does, without a build, so `plan`
never reads a stale one. The provisioner's program goes to
`<schemas-root>/dist/program/<stack>/<environment>`, or `--program-dir`.
`plan`, `build`, `deploy`, `bootstrap`, `destroy`, `outputs` and `unlock`
refuse a local environment, which `stack dev` runs, `secrets set` writes
its `secrets.env`, and `run` runs a job against it. A command
that works on one run of a parameterized environment takes each
parameter's value as `--param pr=123`. `bootstrap`, `secrets set`,
`plan`, `build`, `deploy`, `destroy`, `outputs`, `run` and `unlock` are
built, in
`cli/stack_deploy.go` and `cli/stack_run.go` over `internal/stackdeploy`,
whose public face is in `stack`; the reference page "CLI" lists their
flags. `build` builds the images a deploy would build (section 11.2) and
deploys nothing: it prints each as an `--image` flag and writes no
manifest. A target plugs into them, and into the generated CI, through
eight seams on its `TargetSpec` (D45, D46, D47, D52, D68):

- `State`, a state store: the provisioner's state backend for an
  environment, and each run's deploy manifest. A store that is also a
  `StateLocker` keeps each run's deploy lock beside its manifest (section
  11.2): on gcp an object of the state bucket;
- `Secrets`, a secret store: set, exists and list, keyed by a secret's
  identity (section 4.2) or a credential's secret name;
- `Bootstrap`, the bootstrap of section 7.3;
- `Migrations`, a migration runner, which runs one phase of a database's
  plans where `superschematic-migrate` reaches the database, and gives the
  servers that connect their privileges (section 8.4);
- `Builder`, an image builder: a build request is a server or a job, its
  Dockerfile and its build context, which the deploy writes as an
  archive, and the result is the image by digest. Cloud Build on gcp;
- `CI`, how a generated CI job signs in to a resolved environment as
  `planner` or `deployer` (section 11.3): an identity, a kind and its
  fields, which a CI renderer turns into its own steps, or none yet.
  Workload Identity Federation on gcp;
- `Jobs`, a job runner (`JobRunner`): a request is a run, a job and the
  image the deploy manifest records for it, or for a job whose artifact
  is a bundle, the bundle's digest (`Bundle`), and the runner runs the
  deployed job once, as its platform runs it on its schedule, and returns
  when the run ends, with the last try's error when it fails (section
  8.7). Without it, `stack run` refuses the target's environments. On
  gcp, an execution of the job's Cloud Run job, whose error the runner
  reads from Cloud Logging as the migration job's; on cloudflare, an
  instance of the job's Workflow, whose error is the one its run threw
  (section 18.9);
- `Queues`, a queue runner (`QueueRunner`): a request is a run, a
  database, its DB service and a queue document, and the runner runs the
  document where `superschematic-migrate` reaches the database and returns
  its result, which it keeps out of every log (section 8.8). Without it,
  `stack queue` refuses the target's environments. On gcp, an execution
  of the migration job whose result comes back through the state bucket;
  on cloudflare, the runner on the deploying machine against a Hyperdrive
  database's origin, whose result comes back on its stdout (D96).

A target with none of them resolves and does not deploy. Platform
credentials, such as a DNS platform's API token, come from one function,
`stackdeploy.CredentialsOf`, which bootstrap, `plan`, `deploy`, `destroy`
and `outputs` all read: each is a secret name, the environment variable its
provider reads and what to enter, as the DNS platform resolved them into
`environment.json` under `dns.credentials` (section 6.9). Every run reads each value with the
run's account and hands it to the provisioner, which passes it to the
tool's process for that run only, never to its config, its program or a
file.

`stack prepare [environment...]` runs, with no credentials, all the
project code that `plan`, `build`, `deploy` and `destroy` would otherwise
run beside the target's (D47, amended), in `cli/stack_prepare.go` over
`stackdeploy.Prepare`. It evaluates every service's sidecar documents
through the document harness, writes the build context of each server,
job and worker of the environments whose Dockerfile the build wrote, and
builds each site and each bundle after one frozen install of the
workspace, into a directory, `<output-root>/prepared/<stack>` unless
`--dir` names one: `prepared.json`, `contexts/<deployable>.tar.gz`,
`sites/<site>.tar` and `bundles/<deployable>.tar`. A site's or a bundle's
archive is the tar stream its digest is of (sections 8.10 and 18.5), so
an upload that drops file modes cannot change it. With no environment
named it prepares every one off the local target; `--no-build` writes the
documents alone. Each of the four commands takes `--prepared <dir>`: the
loader then reads each sidecar document a module runs from the directory
(`loader.WithModuleRunner`), refusing one it lacks or whose module or
imports changed since, and starts no Bun; a deploy or a build takes each
context, site and bundle from it, checked against its digest, and
installs and builds nothing. A directory prepared for another stack or
environment, or with `--no-build` for a deploy that builds, is refused.

Every child process a `stack` command, a platform extension or the
document harness starts to run project code, the harness, the
workspace's install, a site's build and a bundle's, and a Go or Rust
server's build (whose cargo runs every dependency's build script and
procedural macros), gets an allowlisted environment (the public
`childenv` package): the path, user, shell, temporary directories,
locale, terminal, `CI`, proxies and certificates, the cache directories,
Bun's install directory and `NODE_ENV`, and Go's and Cargo's own
settings (`GOPATH`, `GOFLAGS`, `GOPROXY`, `GOPRIVATE`, cgo's flags,
`CARGO_HOME`, `RUSTUP_HOME`, `RUSTFLAGS`, `CARGO_BUILD_*`,
`CARGO_PROFILE_*`, `CARGO_TARGET_*` and the like, but not a registry's
token), matched in any case on Windows. `SUPERSCHEMATIC_CHILD_ENV` names
more, a private registry's token say, but never a credential's: no
`GOOGLE_*`, `CLOUDSDK_*`, `GCLOUD_*`, `GCP_*`, `CLOUDFLARE_*`, `CF_*`,
`WRANGLER_*`, `PULUMI_*`, `AWS_*`, `AZURE_*`, `ARM_*` or `ACTIONS_*`
variable, no `GITHUB_TOKEN`, `GH_TOKEN`, `SSH_AUTH_SOCK`,
`DOCKER_AUTH_CONFIG`, `KUBECONFIG`, `VAULT_TOKEN`, passphrase or
superschematic token. The child's home, and the configuration and data
directories under it, are a scratch directory of its own, while
`XDG_CACHE_HOME`, Bun's install cache and the toolchains' homes stay the
user's: Go's module path, build cache and `go env -w` settings, and
Cargo's and rustup's homes, each where the user set it or its tool's
default under the real home; naming `HOME` in `SUPERSCHEMATIC_CHILD_ENV`
keeps the user's home, for a registry configured only in `~/.npmrc`, or
a private Go module fetched with `~/.netrc` or a `~/.gitconfig` rewrite.
That is all it protects: a credential in the environment, or under the
home the child is given. A child runs as the user, and a credentials
file under the user's real home, gcloud's, Pulumi's, wrangler's, npm's,
Docker's or AWS's, stays readable to one that names its path. The
boundary is running the project's code where no credential is: `stack
prepare` first, before signing in or in a shell that holds none, then
`stack deploy --prepared`, as the generated CI does.

A prepared directory's digests are checked against the `prepared.json`
the same prepare wrote, which catches corruption, not forgery: code that
runs in the prepare can change what it makes, and so what the deploy
applies, within what the IR allows, though never reach the deploy's
credentials. Its integrity rests on its provenance. `prepared.json`
records the commit and the CI run (`GITHUB_SHA`, `GITHUB_RUN_ID`), and a
stack command in CI refuses a directory of another commit or run; the
pull request's plan and the hazard gate review what it deploys.

### 11.2 Deploy

`stack deploy <environment>`:

1. decides the image of each server and job: the one `--image` names, by
   digest (`--image shop-api=<repository>@sha256:<digest>`); else a build,
   when the target builds images and the server or job has the Dockerfile
   the stack's build writes (section 8.2), unless its build context is the
   one the image the manifest records was built from; else the image the
   manifest records. One with none of them is refused, and `--no-build`
   builds nothing. A server, job or worker whose platform's artifact is a
   bundle has no image: its bundle is the one `--bundle` names, else a
   build, else the manifest's (section 18.5, D64);
2. plans each database's migration from the model the manifest records
   (D27), with the readers of the schemas root as the readers after the
   rollout, refuses a hazard of a `--fail-on` class (every class by
   default) that no `--allow` nor `--acknowledgments` file (section 8.4)
   acknowledges, and with `--expect` refuses
   plans other than the ones `stack plan --out` wrote; when a migration
   phase is to run, the target's migration runner then readies what the
   phases need, on gcp the runner's image (section 8.4), or refuses the
   deploy;
3. builds the images it decided to build, through the target's
   `Builder`, before anything changes, and pins every image. A platform
   writes a server's image into the graph as its repository path, and the
   deploy pins it: every string property of the server's own nodes equal
   to the repository becomes `<repository>@<digest>`, so the program the
   provisioner renders names each image by digest. It builds each site and
   each bundle there too, publishes the bundles whose digest is new and
   fetches the ones it did not build, pins them, renders the program and
   places each bundle's files beside it (section 18.5);
4. applies infrastructure;
5. needs a value for every secret (section 4.2);
6. runs each database's `expand` steps (`superschematic-migrate apply
   --phase expand`), which keep the servers of the previous version
   working, and the runner then gives the servers that connect their
   privileges; a DB service whose connecting servers changed runs its
   expand phase even with no steps (section 8.4);
7. rolls servers and jobs callee first, a wave at a time, each wave
   returning once the platform reports its servers ready: Cloud Run's provider waits for
   the revision's `Ready` condition, which the startup probe on `/readyz`
   holds back until the server's databases answer (section 7.2);
8. runs each job the environment runs on every deploy, once, through the
   target's job runner, and waits for it, its retries included; a job
   whose last try fails stops the deploy here, before the contract
   (section 8.7, D52, amended);
9. runs the plan's `contract` steps (`--phase contract`), the drops and
   tightenings that the previous version's servers could not survive, once
   none of them runs;
10. applies exposure;
11. writes a deploy manifest to the state bucket after every step and at
    the end: the resolved environment, the IR digest of each service, the
    image of each server and job with the digest of the build context the
    deploy built it from, the digest of each site's files, the bundle of
    each server, job or worker that runs one with each file's hash, and
    each database's applied model with the servers its runner last saw
    connect.

A build context is the repository root as the server's
`Dockerfile.dockerignore` cuts it down, read by BuildKit's rules, written
as a gzipped tarball whose entries carry no time, owner or mode but the
executable bit, so the same files give the same archive on any machine.
The ignore file it holds is not the one on disk: the context is cut down
already, so it names by its literal path only what the patterns leave out
and a build needs anyway, the Dockerfile and itself, and a builder with an
older reading of the patterns, Docker 20.10's, drops nothing (#1388).
The digest of its tar stream decides whether the server changed: it
covers the server's entrypoint module, the generated and runtime modules,
the implementations and the superscalar checkout the image builds from,
or the Dockerfile that pins the release's archives, and nothing the
ignore file leaves out. A context that lacks a path the ignore file takes
in by name, such as a superscalar checkout a CI runner never made, is
refused before the upload. One that holds it under a symbolic link, such as
a `.toolchain/superschematic` that points at a checkout elsewhere, holds
the files the link points at in its place (#1385); any other link stays a
link. On gcp the builder uploads the
archive to the state bucket, under `superschematic/builds/`, and runs a
Cloud Build build of the Dockerfile with BuildKit, as the `builder`
account (section 7.3), which pushes to the stack's repository with the tag
`context-<digest>`. A tag that exists is not built again, so a `stack
build` before a deploy, or a deploy that failed after its builds, saves
the next deploy the build.

Each step of the deploy order is one targeted update of the provisioner's
program (section 6.5), and each migration phase runs between two updates
through the target's migration runner, outside the graph (D45). The plans
depend on what the manifest records, and the graph is a pure function of
the schemas, so a migration is not a node.

A rollout that fails runs no `contract` step, so the previous version's
servers keep working on the expanded schema, and neither does a deploy
whose job of the jobs step fails, which the next deploy runs again. The runner records that
schema as the database's model, and the manifest records it too. The next
deploy plans from it: its plan supersedes the pending `contract`, and any
drop still wanted is in its own `contract` (D27, amended). A migration
phase that fails is recorded in the manifest as pending, on the model the
database held before it, and the next deploy finishes that phase first, as
the runner requires, then plans from where it ends. A server whose wave
did not finish keeps the image the previous deploy recorded, and the
context it was built from, so the next deploy builds it again, or finds
the image the failed deploy built. A build that fails stops the deploy
before it changes anything.

The manifest is the migration baseline, the record of what is running, and
the starting point for a rollback. The manifest records where the last
deploy got to: `deploying` while it runs, then `deployed`, or `failed` with
the step and the error. The bucket keeps every version of it.

Two deploys of one run must not overlap: each plans its migrations and
its images from the manifest the other replaces, and each step's
targeted update is the provisioner's to lock, not the deploy's whole
order. So `stack deploy` and `stack destroy` take the run's deploy lock
before they read the manifest, and release it when they end, whether
they succeed, fail or are interrupted; Ctrl-C stops the step under way,
records the failure and releases the lock, and a second Ctrl-C ends the
process (D46, amended). A second deploy or destroy of the run while one
holds it fails at once, naming the holder, the host, the process, the CI
run when there is one, and when it took the lock:

```text
the deploy lock of Staging is held by a deploy by ana on ana-laptop (pid 4242) since 2026-10-19T09:00:00Z, 12m3s ago;
wait for it to end, or, when it no longer runs, remove its lock with `superschematic stack unlock Staging`
```

The lock is held, not leased: it has no expiry, and only its holder's
release or `stack unlock` removes it. A lease that expired while its
holder was paused (a laptop asleep, a CI runner preempted, a dropped
connection) would let a second deploy start beside the first, which
would go on writing the provisioner's state, the migrations and the
manifest, and none of those writes could check a fencing token. A deploy
whose process is killed leaves its lock; `stack unlock <environment>`
shows it and asks for the run's name, or takes `--yes`, and removes that
lock and no other, so a lock another deploy took meanwhile stays. Each
run has its own lock, as it has its own manifest: members of a
parameterized environment deploy side by side. A deploy holds the lock
by an ID of its own and releases only that ID, so one whose lock a person
removed while it ran leaves the next deploy's lock in place, and says
the two may have run at once. `stack plan` takes no lock, since the
`planner` account writes nothing, and says when a deploy holds one.

The lock is the target's: its state store keeps it when it is a
`registry.StateLocker` (`Lock`, `ReadLock` and `Unlock`, each atomic in
the store). On gcp it is the object
`superschematic/locks/<stack>/<run>.json` in the state bucket, holding the
lock's JSON, created with `ifGenerationMatch=0`, so Cloud Storage creates
it for one writer only, and deleted with `ifGenerationMatch` at the
generation that holds the deploy's ID. `deployer` writes it with the
object admin role it holds on the bucket. On cloudflare it is the same
path in `superschematic-state`, created with `If-None-Match: *` and
deleted once a read shows the deploy's ID (section 18.3). A target whose
store keeps no lock deploys without one, and the deploy says so.

`stack plan <environment>` runs the provisioner's `Plan` over the program
with the images pinned, plans each database's migration the same way, and
prints both, with the secrets that have no value, the servers and jobs
with no image yet, and the records to create by hand for a `manual` domain. It
changes nothing, so the read-only `planner` account runs it. It also names
the superscalar sources the checkout lacks for the images a deploy would
build, read from the ignore file beside each Dockerfile, with the command
that checks them out: a checkout staged with `superscalar-dep.sh
--prebuilt` has the bindings and not the sources. `stack deploy`, `stack
build` and `stack prepare` refuse on the same, before a build and, in a
deploy, before the lock. `stack
destroy` removes a run's resources and its manifest, and `stack outputs`
prints the run's outputs file, or writes it with `--out`, which the
bindings generator reads (section 6.6).

`stack plan` also lists the jobs a deploy runs on every deploy.

`stack plan` builds nothing: it plans each server and job at the image
`--image` names or the manifest records, and lists one with neither among
those with no image yet. It plans a server that runs a bundle at the
bundle `--bundle` names or the manifest records, which it fetches from the
target's store and places beside the program, and lists one with neither
among those with no bundle yet (D64).

### 11.3 Generated CI

A CI renderer writes a workflow per stack from the stack and its resolved
environments (D47). A stack opts in through its config, naming the
renderer:

```ts
// schemas/services/shop-stack/schema.config.ts
export default defineConfig({
  name: "shop-stack",
  kind: SchemaKind.Stack,
  outputs: { ci: { github: { branch: "main" } } },
});
```

Each renderer takes `branch`, which pull requests target and pushes
deploy from, `main` unless set, and `install`, the renderer's directory
unless set. Only a Stack service takes `outputs.ci`, and a renderer no
extension registered fails the build. The Stack kind's `ci` generator
resolves every environment as the `stack` generator does, asks each
environment's target for its identities (`TargetSpec.CI`) and its
provisioner for its tools (`ProvisionerSpec.Tools`), and renders. It
writes the workflow under `<output-root>/ci/<stack>/<renderer>/` and
installs it into the install directory under the repository root,
`.github/workflows/<stack>.yml`, when that directory exists, through
`InstallTargetDir`. Without the directory, or outside a git repository,
it logs why and installs nothing. GitHub Actions (`github`) is the first
renderer. Others are registrations, as provisioners are. A stack without
`outputs.ci` gets no workflow, so an example in a repository with CI of
its own installs nothing. The paths in the workflow are relative to the
repository root, where a CI job starts, and its build writes to the
default output root, `<schemas-root>/dist`, which the `stack` commands
read.

The GitHub workflow:

- **On a pull request:**
  - A `check` job needs no credentials. It installs superschematic, the
    static archives the release ships for the runner's platform (section
    8.2), checked against the digest the binary names, with
    `CGO_LDFLAGS` pointing at them, and the schemas root's packages, by
    the root's lockfile (`bun install --frozen-lockfile` or `npm ci`),
    runs `build-all` over the services root, which resolves every
    environment and checks its graph (levels 1 and 3), and compiles each
    Go server's, job's and worker's entrypoint module
    with `go build -mod=mod` (level 2), in that order and each named for
    its kind, so a job or a worker that no longer builds against its
    implementation fails the pull request as a server does. It runs on a push too. A binary the
    release workflow did not build names no digests, and its archives step
    fails.
  - For a stack with a TypeScript server, job or worker,
    `check` then installs the output root's Bun workspace from the
    lockfile the project commits (section 8.6), `bun install
    --frozen-lockfile` in
    `<schemas-root>/dist`, in a step that names the lockfile. It fails
    when the lockfile is missing, where a frozen install alone would
    install without one, or no longer matches the packages the build
    wrote, and says to run `bun install` there after `build-all` and
    commit it. Then each TypeScript server's, job's and worker's
    entrypoint package, in that order and each named for its
    kind, and
    the implementation of each API one of them imports type-checks with
    `tsc --noEmit` (level 2), through `bun x --no-install`, so the
    compiler is the one the package depends on and the install linked,
    never one bunx downloads. The type-check reads the
    runtime packages as the install linked them: from the registry they
    carry their declarations, while a checkout that `[paths]` names needs
    its build output in the CI checkout, which the image builds for itself
    and the workflow does not.
  - For a stack with a Rust server, job or worker, `check` sets up the
    Rust release `tools.env` pins with the runner's `rustup` before the
    build, which brings the output root's Cargo lockfile up to date with
    it (section 8.6). After the build it fails, in a step that names the lockfile,
    when git does not track the lockfile or the build changed it, and says
    to build every service and commit it. Then each Rust server's, job's
    and worker's crate compiles with `cargo check
    --locked` (level 2), in
    that order and each named for its kind, which checks the
    implementations it depends on. The crates name the runtime checkouts
    `[paths]` names by path, so the CI checkout holds them, as the image's
    context does. The `prepare` job, whose build runs the same update,
    sets up the same release before it, since the runner's own cargo may
    be another.
  - For a stack with a site (section 8.10), `check` installs the same
    workspace from its lockfile, and builds each site with its build
    script in its package, `bun run <build>`, as `stack deploy` does, so a
    site that does not build fails the pull request. The ci generator
    locates each site's package under the repository root, as it locates
    the TypeScript implementations (`CIStack.Sites`).
  - A `prepare` job runs, with no credentials, all the project code the
    cloud jobs need (D47, amended): it installs the schemas root's
    packages, runs the build after the Rust setup, installs the output
    root's workspace when an environment with a cloud job has a site or a
    bundle, and runs `stack prepare` for every environment with a cloud
    job into the runner's temporary directory, which it uploads as the
    artifact `prepared`. It has no `id-token` and no secret, and runs on
    every event a cloud job runs on: when a pull request with a preview
    closes, it builds nothing and prepares the documents alone (`--no-build`),
    which the destroy reads.
  - A `plan` job per cloud environment without parameters runs `stack
    plan` as `planner`, after `check` and `prepare`: the infrastructure
    diff, the migration plans and their hazards (levels 5 and 6).
  - A `preview` job per environment with one parameter runs `stack deploy
    <environment> --param <parameter>=<pull request number>` as
    `deployer` after `check` and `prepare`, a member per pull request,
    and `stack destroy` of that member when the pull request closes, when
    `check` does not run (level 7). An environment with more parameters has no CI
    job, and the workflow says so.
  - A pull request from a fork runs `check` alone: GitHub gives its jobs
    no identity token.
- **On a push to the branch:** a `deploy` job per cloud environment
  without parameters, in the order the environments are declared. The
  first deploys once `check` and `prepare` pass; each later one waits for
  the one before, and for `prepare`. Each runs in a GitHub environment of its own name, so that
  environment's required reviewers approve it. Reviewers are a setting of
  the repository, not of the stack. `workflow_dispatch` runs `check` and,
  from the branch, the deploys.
- Every cloud job downloads `prepared`, installs the schemas root's
  packages with `--ignore-scripts`, which the loader reads the types of,
  and passes `--prepared` to its stack commands. It runs no build, no
  sidecar document and no package's script, and sets up Bun or Node.js
  for the scriptless install with no Actions cache (setup-bun's
  `no-cache`, setup-node's `package-manager-cache: false`), which a job
  that runs the dependencies could write. `prepare` set up Bun, at
  `tools.env`'s release even in a project whose schemas root installs
  with npm, built each site and bundle, and wrote each image's build
  context. Jobs,
  workers and buckets need nothing more of the workflow: the deploy
  builds a job's or a worker's image through the target's builder, from
  its prepared context, as a server's, and a bucket, a job's schedule and
  a worker pool are resources of the graph.
- One deploy at a time per environment, and one preview job per member,
  neither cancelled by the next. A plan job has a group per pull request
  and environment: GitHub keeps one pending job per group and cancels the
  one it replaces, so a plan sharing the environment's group could cancel
  a pending deploy. A plan that meets a running deploy's lock fails, and
  runs again.
- Local environments have no job. Level 4 runs on an engineer's machine.
  The workflow's header names each environment that has no job and why.
- **The queue workflow (#673).** A stack whose DB services declare a
  queue (`CIStack.Queues`) gets `<stack>-queue.yml` beside its workflow,
  which `check` holds current as it holds the stack's. It runs on
  `workflow_dispatch` alone, from the branch, and takes the environment,
  a choice of the cloud environments without parameters whose target
  runs queue operations (`CIEnvironment.Queues`) and whose deployer has
  an identity; the queue, a choice of the stack's `<db>.<Queue>`; the
  operation, `dead`, `retry`, `drop` or `backfill`; `ids`, a string; and
  `all`, a boolean. Its `prepare` job, with no credentials, refuses IDs
  or `all` for `dead` and `backfill`, runs `stack queue <operation>
  --check`, which resolves the environment and checks the queue and the
  IDs, and prepares the documents (`stack prepare --no-build`). A
  `queue-<environment>` job then runs in the GitHub environment of its
  name, signs in through `cloudSetup` as the `deployer` the deploy job
  signs in as, and runs the operation with `--prepared`; `dead` runs with
  `--redact`. Every input reaches a command through the step's `env`.
  One operation runs at a time per environment, in a concurrency group
  apart from the deploy's, which a pending queue job would otherwise
  cancel. The four points D96 left open are settled so:
  - *The log* holds each dead message's ID, attempts and death and the
    counts, never a message or its last error, which may hold personal
    data: a workflow's log is read by everyone who reads the repository,
    the world for a public one. No input turns `--redact` off; an
    operator reads a message from their own machine.
  - *Approval*: every operation, a listing too, runs from the dispatch's
    inputs once the GitHub environment's required reviewers approve the
    run, whose `run-name` holds the operation, the queue, the
    environment and the IDs. No operation is committed and reviewed in a
    pull request first: a dead message's ID is the run's data, not the
    project's, and a committed operation would wait for a merge and stay
    in the tree. The job holds the deployer's credentials whatever it
    runs, so a listing is approved as a retry is.
  - *Inputs* are validated twice before anything signs in: GitHub refuses
    a choice outside the options the build wrote from the stack, and
    `--check` refuses the rest, before anyone is asked to approve.
  - *Credentials* are the deployer's, in the same GitHub environment: on
    gcp Workload Identity Federation as `<stack>-deployer`, which admits
    a dispatch of the branch in the environment's GitHub environment
    (D69); on cloudflare the deployer's token, the state's passphrase,
    which a D1 queue's outputs need, and each Hyperdrive database's
    origin connection string (D96). Only the steps that run `stack queue`
    read them. A narrower operator account, which could run the
    migration job and read the manifest alone, is a bootstrap change on
    each target, and is not built.

Each cloud job signs in through the target's CI identity (`TargetSpec.CI`):
on gcp, Workload Identity Federation through the pool bootstrap creates,
as `<stack>-planner` or `<stack>-deployer`. Each account admits only the
runs of the jobs that sign in as it (section 7.3, D69): a `plan` job's
pull request as `planner`; a `deploy` job's push to the branch, or manual
run of it, as the `deployer` of its project only in the GitHub
environment of its name, so that environment's required reviewers stand
between a pull request and the account; and a `preview` job's pull
request as the `deployer` of the preview's project. `plan` and `preview`
jobs run in no GitHub environment. A pull request that edits the workflow
to name a GitHub environment or another account still runs as a pull
request, which only the planners and the deployer of a preview's project
admit, and only from the stack's workflow (#646). The provider's name holds the project's number, `projectNumber`
(section 7.1), which bootstrap records.
An environment without it has no cloud jobs, and the workflow names the
bootstrap to run. `google-github-actions/auth` signs in, and its
credentials file gives superschematic and Pulumi application default
credentials. The action exports the file's path and the project to every
later step of the job, and its `id-token: write` lets any step ask GitHub
for an identity token, so a cloud job runs no project code at all (D47,
amended): its steps are the checkout, superschematic's releases, the
package manager's set-up, the schemas root's install with no scripts, the
provisioner's tools, the download of `prepared`, the sign-in, last, and
the stack commands, which start no Bun, install or build. Its Bun or
Node.js is downloaded from its release, never restored from the Actions
cache, and only superschematic's release installs write `$GITHUB_PATH`
or `$GITHUB_ENV`, which persist to the later steps. The artifact is kept
one day. The pull
request's lockfiles, their packages' scripts, the build, each site's and
bundle's build and the sidecar documents run in `prepare`, which holds
no identity token and no secret. `TestCloudJobsSignInLast` holds every
golden's cloud jobs to those steps. A fork's pull request has no cloud
job, and a pull request from the repository runs the workflow it
carries, which its author could change anyway, so this guards the
credentials against the code a pull request's dependencies bring, not
against its author. The cloud jobs install the provisioner's tools: the Pulumi
provisioner declares the `pulumi` CLI at the release of the Pulumi SDK it
is built with. A job that installs Bun installs `tools.env`'s release, the
one a TypeScript server's image runs on, and a job that installs an npm
project's packages sets up Node.js at `tools.env`'s `NODE_VERSION`
(`cigen.NodeVersion`), the release this repository's CI runs Node on,
rather than whichever release is the current LTS.

The workflow installs the release of superschematic that generated it,
the version of the root module in the binary's build information, from
its repository's release page, checked against the release's
`SHA256SUMS` and by the version the binary reports (`--version`). When
an app of any stack of the services root needs the `topcoat` extension
(D78), every job installs and runs the release's `superschematic-topcoat`
the same way, since every job builds the whole root (D47, amended). A
binary built from a checkout is no release, so its
workflow's install step fails and says to generate again with a released
binary. Every action is pinned by commit, and the file holds no
timestamp. The build cache keys the workflow on the stack's inputs, which
hold its config, on the binary, which names the release, and on the
root's other stacks, whose apps choose the binary. Only servers whose build context changed
are built and rolled (section 11.2), so the workflow builds and deploys
whatever the deploy decides is affected, and needs no list of its own.

The archives `check` installs are the ones `stack dev`, `stack run` and
`superschematic env` fetch outside CI, for the machine's platform, into
the user's cache, checked against the same digests (section 8.3).

## 12. Core changes

Built. The IR, loader, envgen, generator, registry and CLI changes this
design needed are in the code, and the commits that made them record each
one (`git show e8e685a51:docs/stack-model.md` has the list as it was).

## 13. Module layout

- **The root module:** the Stack kind, the resolver, the registry specs,
  the `local` target, the generic connector with its pinned pulumi-tls
  schema (`internal/stack/generic`, D63), the `stack` commands, and the
  `ci` generator with
  the `github` CI renderer (`internal/generator/cigen`): a workflow is
  text, with no dependency to keep out of the core (D47).
- **`extensions/gcp`**, a Go module of its own (D1): the gcp target's
  platforms, connectors and Cloud DNS platform, its policy rules, and its
  pinned provider schemas with the tool that keeps them current (sections
  6.4 and 7), and its bootstrap, secret store and state store over Google
  Cloud's client libraries (section 7.3), which stay out of the root
  module, its image builder and migration runner (D46), and its job
  runner (D52).
- **`extensions/pulumi`**, a Go module of its own: the provisioner and the
  binding generator (sections 6.5 and 6.6). Built: it registers provisioner
  `pulumi`, its `bindings` package is the generator, and it joins
  `make test` and CI.
- **`extensions/cloudflare`**, a Go module of its own: the Cloudflare DNS
  platform and its pinned pulumi-cloudflare schemas (sections 6.4 and
  6.9), kept current by the gcp target's tool, which both share through
  `stack/providerschema`. Built. The cloudflare target (section 18,
  D64), with Workers, D1, R2, sites and Cron Triggers, joins it.
- **`extensions/embedded`**, a Go module of its own: the embedded target
  (section 19, D116), its platforms, connectors and policy rules. It has
  no provisioner and no deploy seam: an environment on it builds as one
  binary, which the core's stack build writes the crate of and `stack
  build` builds.
- **`extensions/kubernetes`**, a Go module of its own: the kubernetes
  target (section 21, #634), its server, job, worker and deriver
  platforms, their http connectors, policy rule and pinned
  pulumi-kubernetes schemas. The binary links it and pins
  its provider (`kubernetes.ProviderVersion`); it names no deploy seam
  yet.
- **`extensions/workerd`**, a Go module of its own: the workerd target
  (section 22, #1086), its platforms, connectors, policy rules, closed
  resource schemas, state store and migration runner. It imports
  `extensions/kubernetes` for the pinned pulumi-kubernetes schemas an
  environment that sets `kubernetes` lowers to.
- **`extensions/oidc`** and **`extensions/lake`**, Go modules of their
  own: the `oidc` auth provider (#1195) and the `lake` generator (#1200).
- **`cmd/superschematic`**, a Go module of its own: the installed binary.
  Built: it is a distribution of the core and the official extensions,
  `official.Extensions()` in `cmd/superschematic/official`: gcp,
  cloudflare, tailscale, embedded, resolvers, keyauth, lake, oidc,
  kubernetes, workerd, and pulumi with the provider versions of gcp,
  cloudflare, tailscale, kubernetes and the generic connector's key and
  rotation nodes, so the provisioner installs each
  provider at the release whose schemas the target, the DNS platform or
  the generic connector checks against. An engineer installs one binary and gets every official
  target. `extensions/topcoat` is not linked (D44); its own binary links
  it. A release builds this binary and tags the module with the others.

The Pulumi SDK and the GCP client libraries stay out of the root module, as
the compiler keeps its TypeScript parser out of the runtimes. The root
module never depends on an extension module.

The installed binary is no longer the core-only program. Goal 2 of
`docs/extension-model.md` still holds: `cli.New(cli.Config{})` is the
core-only program, `internal/cmd/superschematic-core` in the root module.
It is never shipped, and `internal/` says so: it is not a second binary to
install. The checks that prove the core works with no extension linked
run it (`make cli-smoke`, the examples' scripts), and so does `make
behaviors`, which needs only the core. A downstream distribution links
whichever official extensions it wants beside its own, in the same way.
Every module keeps its `replace` directives in a release, and `go install`
at a version refuses a module that has any, so
`go install .../cmd/superschematic@<version>` does not work: the binary
comes from a release's download or from `make build` in a checkout.

Not taken:

- A second binary beside a core-only `superschematic`, which would make
  users choose a binary by task.
- Targets and provisioners as separate executables the core starts at
  deploy time, as Terraform loads providers. That adds a versioned protocol
  between processes, and section 2 of `docs/extension-model.md` rules out
  loading code at run time. Revisit it only if third parties need to ship
  a target without rebuilding the binary.
`extensions/deploy` and `extensions/platform` are retired (D30, amended):
the stack targets replaced them.

## 14. Milestones

Each milestone is built. What has not run live is tracked in the
[issues labeled `decision`](https://github.com/parable-work/superschematic/issues?q=label%3Adecision).

1. **Wiring with no cloud.** Derived config fields, the Go entrypoint, the
   `local` target and `stack dev`. `TestStackDevRunsTheShop`
   (`examples/acme-shop/go`) runs acme-shop end to end on the generated
   entrypoints, every URL, port and connection string from the resolved
   `environment.json`.
2. **Model, resolver and seams.** The Stack kind, environments,
   `environment.json`, the registry specs, and levels 1 to 3 in CI; a test
   extension adds a platform and a provisioner with no core edit.
3. **GCP and Pulumi.** Bootstrap, the gcp platforms and connectors, the
   DNS platforms, the Pulumi provisioner, Cloud Build, secrets, `plan` and
   `deploy`. acme-shop ran live on a fresh project in `us-central1` on
   2026-10-07, from a binary built from a checkout. That run did not cover
   a domain, its load balancer or either DNS platform, secrets, Workload
   Identity Federation, a parameterized environment, or a calling server's
   network.
4. **Service auth.** Admission and identity (section 9) on Cloud Run
   (D37, D51, D57). It has not run on Cloud Run.
5. **Database lifecycle.** The migration plan and apply step in deploys,
   the hazard gate and the deploy manifest (D45, D46). Milestone 3's run
   applied an expand phase on Cloud SQL; no contract phase has run there,
   nor has the deploy lock.
6. **CI generation and parameterized environments.** A stack's
   `outputs.ci` writes its GitHub Actions workflow (section 11.3, D47). No
   generated workflow has run on GitHub.
7. **Breadth.** TypeScript and Rust servers, jobs and scheduled jobs,
   buckets, queues and workers, static sites, the generic connector
   (section 6.2) and the cloudflare target (section 18). Not built: a
   mixed environment's deploy (section 6.2 lists what it needs) and key
   rotation. The second target is done when acme-shop's storefront has run
   live on Workers and a D1-backed TypeScript API has run live (section
   18.15).

## 15. Open questions

Settled, each in the section it names: the binary (section 13),
environments that mix targets (sections 6.2, 6.3 and 6.9), typed settings
in TypeScript (section 4.3), shared secrets (section 4.2), where a server's
implementation lives (sections 3.3 and 8.5), the resource vocabulary
(section 6.4) and references in `schema.config.ts` (D34, D41).

## 16. What the source tree taught

The source tree's generator grew a deploy family for a distribution:
## 17. What the distribution's deploy family taught

A distribution built a deploy family on the source tree's generator:
`resourcesgen`, `chartgen`, `argogen`, `helmvaluesgen`, `mergedvalues`,
`stacksgen` and `suitesgen`.

Kept:

- environment kinds with a rule per kind for building an address, which
  become platforms and connectors here;
- one edge graph that drives both addresses and network rules;
- completeness checks of values against `@envVars`;
- deploy-time placeholders kept out of generated files, which become
  parameters here;
- hand-written configuration layered over generated output, which becomes
  bindings here rather than raw values files.

Not kept:

- an executable TypeScript model flattened to string handles and resolved
  again in Go, with validation in three places and derivations written in
  two languages;
- names restated and then checked for agreement instead of derived:
  service names, identity lists, the env-var names on edges;
- connection strings built inside Helm templates, where the model cannot
  see them;
- raw Helm and YAML strings inside the model;
- a closed set of environments, and one cloud built into the generators.

## 18. The cloudflare target

`extensions/cloudflare` builds this section beside its Cloudflare DNS
platform (section 6.9) (D64):
- the target;
- its Workers, Cron, D1, R2 and site platforms and their connectors;
- its Hyperdrive platform, for a Postgres outside Cloudflare, and its
  drainer platform, for queue workers, and their connectors (D92);
- the policy rules;
- the pinned schemas at pulumi-cloudflare 6.25.0;
- bootstrap, with the R2 state bucket, the Secrets Store and the CI
  tokens;
- bundles, D1 migrations from the deploying machine, and the site
  publisher.

An environment on `cloudflare` runs only on Cloudflare. A Worker in a gcp
environment, or a Worker calling Cloud Run, waits for mixing: the generic
connector (section 6.2, D63), plus a place for a platform's account and
token outside its target's values.

### 18.1 What the engineer enters

```ts
@environment({
  target: "cloudflare",
  cloudflare: { accountId: "0123456789abcdef0123456789abcdef" },
  domain: "staging.acme.dev",
  dns: { cloudflare: { zone: "acme.dev", zoneId: "023e105f4ecef8ad9ca31a8372d0c353" } },
})
export abstract class Staging {}
```

- **`accountId`** is required: 32 hex digits, from the dashboard.
- **`workersSubdomain` and `secretsStoreId`** are recorded by bootstrap
  beside `accountId`, through D47's `BootstrapValue`, and a person may
  correct them:
  - `workersSubdomain` names the account's workers.dev subdomain, under
    which an exposed Worker without a domain is reached;
  - `secretsStoreId` names the account's Secrets Store, which every
    secret binding names.
- **`telemetry`** is optional: `{ endpoint }` turns trace export on for
  each server and job, to that OTLP/HTTP collector, with `sampleRatio`
  the share of traces sampled (section 18.5). The endpoint is an `https`
  URL with no userinfo, query or fragment, or `http` to loopback, since
  the bindings are plain text. `headersSecret` names a stack secret,
  `<Type>.<FIELD>`, whose value is the collector's headers, bound from
  the Secrets Store (section 8.11, #644).
- **`domain`** is optional. With a domain, `dns` must be `cloudflare`, the
  target's default DNS platform, and its zone must be in the same account.
- **Secrets** come through `stack secrets set`.
- **The token and passphrase.** The engineer's token is in
  `CLOUDFLARE_API_TOKEN` and the state's passphrase in
  `PULUMI_CONFIG_PASSPHRASE`, in the shell that runs the `stack` commands,
  as gcp's commands use the shell's application default credentials.
  `stack bootstrap` also reads the bootstrap's own passphrase in
  `SUPERSCHEMATIC_BOOTSTRAP_PASSPHRASE` (section 18.3).

`stack init --cloudflare-account <id>` writes the environment and
`src/cloudflare-target.ts` with the target's types, as it writes gcp's
(D59). At a terminal, init asks for a cloudflare environment and its
account when no gcp one is added. Every line is built:

```ts
declare module "@superschematic/stack" {
  interface Targets {
    cloudflare: {
      values: { accountId: string; workersSubdomain?: string; secretsStoreId?: string; telemetry?: { endpoint: string; sampleRatio?: number; headersSecret?: string }; drainerTick?: string };
      server: { logs?: boolean; compatibilityDate?: string; cpuMs?: number; placement?: "smart"; telemetry?: boolean };
      database: { locationHint?: "wnam" | "enam" | "weur" | "eeur" | "apac" | "oc"; jurisdiction?: "eu" | "fedramp" | "us" } | { hyperdrive?: string; caching?: boolean };
      job: { cpuMs?: number; logs?: boolean; telemetry?: boolean };
      worker: { logs?: boolean; cpuMs?: number; telemetry?: boolean; drainSeconds?: number };
      site: {};
      bucket: { locationHint?: "wnam" | "enam" | "weur" | "eeur" | "apac" | "oc"; storageClass?: "Standard" | "InfrequentAccess"; deleteAfterDays?: number; jurisdiction?: "eu" | "fedramp"; cors?: { origins: string[]; methods: ("GET" | "HEAD" | "PUT" | "POST" | "DELETE")[]; headers?: string[]; exposeHeaders?: string[]; maxAge?: string }[] };
    };
  }
}
```

A database's settings are D1's or Hyperdrive's, whichever platform its
first dialect places it on (`TargetSpec.DatabasePlatforms`, section 18.6),
and a worker's are the drainer's (section 18.9) (D92). There is no `app`
key: resolution refuses the kind on this target, saying why and where an
app runs (`TargetSpec.Unplaced`, section 18.15, D78).

### 18.2 Realization

| Stack concept | cloudflare |
| --- | --- |
| server | A `cloudflare:index/worker:Worker` (`<deployable>.worker`) named `<stack>-<env>-<deployable>`, as every name in the account is (below), in infrastructure, with Workers Logs on unless `logs: false` (`observability.enabled` and `observability.logs`), workers.dev on only for an exposed server without a domain, and previews off (`subdomain.enabled`, `subdomain.previewsEnabled`). Each rollout makes a `workerVersion` (`<deployable>.version`, on the worker's `id`) and a `workersDeployment` (`<deployable>.deployment`) sending 100% of traffic to it. The version holds the server's bundle (`main.js`, `application/javascript+module`; `main.js.map`, `application/source-map`; and `superscalar_wasm_bg.wasm`, `application/wasm`, the name superscalar's `workerd` build imports it by; each a `contentFile` under `artifacts/<server>/{bundle-digest}/` with its pinned `contentSha256`), `mainModule: main.js`, the compatibility date the extension pins (`cloudflare.CompatibilityDate`, 2026-09-15) unless set, `compatibilityFlags: ["nodejs_als"]` (section 18.5), `limits.cpuMs` and `placement.mode` from the settings, and the server's config as bindings. Its address is `https://<name>`, the host a service binding's requests carry. TypeScript only, and an API over the user model only when its authDb is on Hyperdrive, where its identity store runs (D92); a name over 63 characters, or under a parameter 63 before the parameter's value, is refused as unrealizable, the refusal listing each part of the name with its length and naming the longest to shorten. |
| config | Each literal, parameter and derived variable is a `plain_text` binding named as the variable. A derived member flagged secret is a `secret_text` binding referencing the output that holds it. A `Secret<T>` field is a `secrets_store_secret` binding named after the field, with the environment's `secretsStoreId` and its secret's `SecretName`; without a `secretsStoreId` the server is refused, saying to run bootstrap. A D1 database, a Hyperdrive config, an R2 bucket or a callee Worker is a binding named after the derived field, which the value names: `d1: {binding, database}` a `d1` binding of the database's id, `hyperdrive: {binding, config}` a `hyperdrive` binding of the config's id (D92), `binding: {name, worker}` a `service` binding to the Worker, and a bucket's `binding`, a name, an `r2_bucket` binding of the bucket its `name` names. Bindings are sorted by name, and two of one name are refused. |
| database | A `d1Database` per hosted DB schema, `<stack>-<env>-<db>`, with a suffix under a parameter, and `sqlite` dialect: the node `<database>.d1.<db>`, in infrastructure. `locationHint` and `jurisdiction` become `primaryLocationHint` and `jurisdiction`; D1 ignores the hint under a jurisdiction, so both together are refused. A database whose DB services list postgres first is on `cloudflare.hyperdrive` instead: a database of a Postgres outside Cloudflare, no node, reached through the Hyperdrive config whose id its settings name (section 18.6, D92). |
| sql edge | `cloudflare.workers-d1` derives `d1: { binding: "<FIELD>", database: <uuid output> }`, the uuid an output of the database's node. The platform writes `{type: "d1", name: <binding>, id: <database>}` beside the field's two `plain_text` variables, and the binding is the grant: D1 has no roles, so a Worker bound to a database reads and writes all of it, and the edge has no node. To a database on Hyperdrive, `cloudflare.workers-hyperdrive`, `cloudflare.cron-hyperdrive` and `cloudflare.drainer-hyperdrive` derive `hyperdrive: { binding: "<FIELD>", config: <the settings' id> }`, and the Worker connects as the config's user. |
| migration | The runner on the deploying machine, against `d1://<accountId>/<uuid>`, each uuid read from the applied graph's outputs, with the run's token and no privileges (section 18.6). A database on Hyperdrive is migrated on its origin, the connection string in the shell's `HYPERDRIVE_ORIGIN_<DB>`, once the runner has read the config and found it names that database (D92). |
| queue operation | `stack queue` on a database on Hyperdrive: the runner on the deploying machine, `superschematic-migrate queue`, on its origin, with the connection string and the check a migration has (section 18.6, D96); on a D1 database, the runner there too, at its `d1://` URL, the uuid the deploy's outputs hold, with the shell's token (D68). |
| http edge | A service binding `{type: "service", name: <binding>, service: <callee's Worker>}`, and D37's signed token with the younger of the edge's two rotating key slots, the generic connector's (section 9.2): per slot a `tls:index/privateKey:PrivateKey` node `<caller>.calls.<callee>.key.<slot>` (D63) and the `time:index/rotating:Rotating` node that replaces it, in infrastructure. The value is `{url: "https://<callee's Worker>", binding: {name, worker}, credential: {source: signed-token, issuer, audience, slots: {a, b}}}`: the binding's name is the derived field's, its worker the output `name` of the callee's `worker` node, the issuer the caller's deployable, the audience the callee's, and each slot's key its node's `privateKeyPemPkcs8`, a secret member, beside the time it rotates. The callee's callers field gets the edge's issuer: the caller, both nodes' `publicKeyPem`, EdDSA, at most 300 seconds. A call between two APIs one server serves derives the server's own address alone (section 18.10). |
| internal server | No workers.dev, no custom domain and no route: only a service binding reaches it. |
| bucket | An `r2Bucket` (`<bucket>.bucket`, in infrastructure), `<stack>-<env>-<bucket>`, with a suffix under a parameter, its `location` the settings' `locationHint`, its `storageClass` theirs, and its `jurisdiction`, `eu` or `fedramp`, theirs, which a location hint beside it is refused with. `deleteAfterDays` becomes an `r2BucketLifecycle` (`<bucket>.lifecycle`) whose one rule deletes each object that many days after it was written, and `cors` an `r2BucketCors` (`<bucket>.cors`) with a rule per element, `cors-1`, `cors-2` (D148). Its address is the node's output `name`. A name R2 refuses, outside 3 to 63 lowercase letters, digits and hyphens, and the name of either bucket bootstrap makes, are refused as unrealizable. |
| bucket edge | An `r2_bucket` binding named after the field, and an `accountToken` (`<caller>.r2.<bucket>.token`, in infrastructure), `<stack>-<env>-<caller>-<bucket>` with a suffix under a parameter, whose one policy allows Workers R2 Storage Bucket Item Write on `com.cloudflare.edge.r2.bucket.<account>_<jurisdiction>_<bucket>`, `default` for a bucket in no jurisdiction: the bucket's objects alone. The value is `{name, binding, r2: {account, jurisdiction?, accessKeyId: <token id>, token: <token value, secret>}}`. |
| site | A Worker of `cloudflare.sites` per site, named as a server's is, workers.dev on without a domain, whose version holds the site's files as `assets.directory` `artifacts/<site>/{site-digest}` with `htmlHandling` and `notFoundHandling` `none` and `runWorkerFirst: ["/__superschematic/*"]`; the script the extension embeds, `site.js`, as its one module, inline (`contentBase64`); an `assets` binding, `ASSETS`; `SITE_CONFIG`, a `plain_text` binding composed from the site's bindings; and `SITE_FALLBACK` when it has one (section 18.8). Its address and public address are both `https://<label>.<domain>`, the label the site's name, or `https://<name>.<workersSubdomain>.workers.dev`, the name its Worker's. |
| site edge | `cloudflare.site-workers` derives the server's public address, which goes in the site's config, and the core puts the site's origin in the server's CORS field (section 8.10). |
| job | A Worker of `cloudflare.cron` per job, named as a server's is, workers.dev off, whose version runs the job's bundle, built from `scheduled.ts`, with `limits.cpuMs` from `cpuMs`, under a `workersCronTrigger` (`<job>.schedule`) on the job's schedule in UTC once the deployment is there, and a `workflow` (`<job>.workflow`) named as the Worker, of the class `JobRun` its bundle exports, through which the job runner runs it once; the version binds `SUPERSCHEMATIC_BUNDLE` to its bundle's digest. A job with no schedule has a Worker, its Workflow and no trigger. Its edges are its API's, through `cloudflare.cron-workers`, `cloudflare.cron-r2` and `cloudflare.cron-d1`, whose values are the server's connectors': a job calls even an API it serves through a service binding, and its Worker depends on each Worker it binds. TypeScript only; a schedule in another time zone, and a timeout times tries over 15 minutes, are refused as unrealizable (section 18.9). |
| worker | A Worker of `cloudflare.drainer` per worker, named as a server's is, workers.dev off, whose version runs the worker's bundle, built from `drain.ts`, with `WORKER_CONCURRENCY` and `WORKER_DRAIN_SECONDS` as `plain_text` bindings, under a `workersCronTrigger` (`<worker>.schedule`) firing every minute by default or on the cron of the worker's `tick` / environment's `cloudflare.drainerTick` (up to `1h`); when `tick > 1m`, the version also binds `WORKER_TICK_SECONDS`, `WORKER_SELF_WAKE`, and a service binding to its own wake relay so quiet Cron firings exit immediately on empty queues and backlogs or upcoming retries/deadlines self-wake before the next cron. On more than one instance (#670), the version binds `WORKER_INSTANCES`, `WORKER_SELF_WAKE` and the service binding to its own wake relay, and each firing starts a run of the worker's Workflow per instance past its own. Each firing claims the worker's queue on Postgres through Hyperdrive (or on D1) for the window. Its edges are its API's, through `cloudflare.drainer-workers`, `cloudflare.drainer-r2`, `cloudflare.drainer-hyperdrive` and `cloudflare.drainer-d1`. TypeScript only; more than 25 instances (`MaxDrainerInstances`), `maxInstances` over `instances`, and a window and grace over the firing's CPU time are refused as unrealizable (section 18.9, D92). |
| secret | A Secrets Store secret `<Stack>-<Environment>-<Type>-<FIELD>`, written by `stack secrets set`. A member of a parameterized environment reads its environment's. |
| exposure | A `workersCustomDomain` (`<deployable>.domain`) for `<label>.<domain>`, the label the deployable's name with a suffix under a parameter, in the exposure step; Cloudflare writes its DNS record and certificate. Without a domain, the public address is `https://<name>.<workersSubdomain>.workers.dev`, the Worker's name, and an environment that exposes a server without a domain and records no `workersSubdomain` is refused, saying to run bootstrap. |
| parameter | Names are suffixed with the parameter's value. Each member gets its own D1 database and R2 bucket, and the target's `DestroyPreparer` (`TargetSpec.PreDestroy`) empties the bucket before the member's destroy. Secrets are the environment's. |

**Names.** One account may hold several stacks and several environments
of each, so every name an environment gives a resource in its account
holds the stack, the environment and what it is for: a Worker of a
server, a job or a site is `<stack>-<env>-<deployable>`, a D1 database
`<stack>-<env>-<db>`, an R2 bucket `<stack>-<env>-<bucket>` and a bucket
edge's token `<stack>-<env>-<caller>-<bucket>` (`cloudflare.AccountName`):
each part in kebab case, with nothing but lowercase letters, digits and
single hyphens. A member of a parameterized environment appends each
parameter's name and value: `acme-shop-preview-shop-api-pr123`. calls-stack's
Staging and Production, in one account, are
`calls-stack-staging-shop-pricing` and `calls-stack-production-shop-pricing`.
A workers.dev host is the Worker's name; a custom domain's host is the
deployable's name under the environment's domain, which tells
environments apart already. A Secrets Store secret already holds the
stack and the environment, and bootstrap's tokens are the stack's in the
account, not an environment's.

A Worker reaches a callee through its binding, exposed or not, so no
caller waits for the exposure step. A call between two APIs that one
server serves stays in process: `fetch.ts` hands it to the server's own
app. Its endpoint is the Worker's address, `https://<server>`, with no
credential, so when the callee has a service clause the client sends the
server's loopback credential (section 9.2) whenever its endpoint carries
none: `fetch.ts` generates the key within the isolate's build, as
`main.ts` does at start, and the request never leaves the isolate, so the
token does not either, whatever host the endpoint names (D64, amended). A
job's `scheduled.ts` holds no key: an API it calls is another
deployable's. The `worker` node is in infrastructure, so a callee exists before
any caller's version binds to it, and the waves (section 5.3) put each
callee's version first. The caller's `worker` node depends on each
Worker its service bindings name, since Cloudflare refuses to delete a
Worker another Worker's binding names: a destroy removes the caller,
with its bindings, first.

### 18.3 State, bootstrap and CI

**State.**
- Pulumi's backend is `s3://superschematic-state` on R2's S3 endpoint,
  `https://<accountId>.r2.cloudflarestorage.com`, with region `auto` and
  path-style addressing:
  `s3://superschematic-state?endpoint=<endpoint>&region=auto&use_path_style=true`
  (`cloudflare.StateURL`), the AWS SDK v2 parameters of the CLI's blob
  store. One bucket serves every stack in the account. Bootstrap's own
  graph is kept apart, in `superschematic-bootstrap`
  (`cloudflare.BootstrapURL`), under a passphrase of its own.
- At each run, the store verifies the token through
  `GET /accounts/{id}/tokens/verify`, falling back to
  `/user/tokens/verify` for a user token, and returns `StateBackend.Env`:
  - `AWS_ACCESS_KEY_ID` is the token's id;
  - `AWS_SECRET_ACCESS_KEY` is the hex SHA-256 of its value;
  - `PULUMI_CONFIG_PASSPHRASE` comes from the shell;
  - `AWS_SESSION_TOKEN`, `AWS_SECURITY_TOKEN`, `AWS_PROFILE` and
    `AWS_DEFAULT_PROFILE` are cleared and `AWS_CONFIG_FILE` and
    `AWS_SHARED_CREDENTIALS_FILE` point at the null device, so no AWS
    setup of the shell's reaches the S3 backend in place of the token's.
- A run without the passphrase, or without a token, is refused before
  Pulumi starts, with what to set.
- Deploy manifests are written to
  `superschematic/manifests/<stack>/<run>.json` and to a history copy,
  `…/<run>/<RFC 3339>.json`, in UTC to the millisecond, since R2 keeps no
  versions. The copy is written first, so every manifest that was ever
  current has one, and a destroy deletes the current one and keeps the
  history.
- Each run's deploy lock (section 11.2) is
  `superschematic/locks/<stack>/<run>.json`, holding the lock's JSON.
  `Lock` writes it with `If-None-Match: *`, so R2 creates it for one
  writer only; a write that loses to another in flight finds no lock and
  writes again, up to three times. `Unlock` reads it back and deletes it
  only when it holds the ID asked for, with a plain DELETE: whether R2
  honors a conditional one has not been checked, so a lock that `stack
  unlock` removed and another deploy took between that read and that
  delete would go too. Only a person's `stack unlock` of a lock its holder
  still holds opens that window, a read and a delete wide (D64, amended).
- Bundles are kept under `superschematic/bundles/<stack>/<deployable>/<hex>/`
  and site files under `superschematic/sites/<stack>/<site>/<hex>/`. Each
  prefix gets a marker object, `__superschematic/files`, written last, as
  gcp's site publisher does, and a publish whose marker is there puts
  nothing. Each file carries as metadata the hex SHA-256 of its content
  (`sha256`) and the mode it was published with (`mode`, 644 or 755).
  `Fetch` refuses a prefix with no marker, checks each file against its
  SHA-256 and restores its mode, and the core checks the whole against the
  digest. No lifecycle rule applies, since these are what `--bundle` and
  `--site` roll back to.

**Bootstrap.** `stack bootstrap <environment>` runs per account with the
engineer's token, which needs to:
- read the account and create R2 buckets;
- create account API tokens;
- create or read the Secrets Store;
- write Workers, D1, and the zone's Workers routes and DNS, if the same
  token also deploys.

It then:
1. verifies the token and the account;
2. creates the state bucket and the bootstrap bucket,
   `superschematic-bootstrap`, directly, since Pulumi needs them first.
   An account whose bootstrap state an earlier release kept in the state
   bucket (`.pulumi/stacks/<stack>-bootstrap/`) is refused: the planner's
   token reached it there. The refusal says to delete the stack's three
   tokens in the dashboard, since they were readable, and the bootstrap
   project's objects under `.pulumi/` in the state bucket, and to run
   bootstrap again, which mints new tokens in the bootstrap bucket.
   Bootstrap moves nothing itself;
3. handles two passphrases, each the same way: the state's, in
   `PULUMI_CONFIG_PASSPHRASE`, which CI holds, and the bootstrap's own, in
   `SUPERSCHEMATIC_BOOTSTRAP_PASSPHRASE`, which encrypts the CI's tokens in
   the bootstrap's state and which no CI job holds:
   - Without one, it generates 32 random bytes and prints them once, saying
     where to keep them: the password manager, and for the state's, the
     GitHub secrets below. A bucket that holds Pulumi state and no check
     gets no generated passphrase, which would not decrypt it.
   - With one, it checks it against `superschematic/passphrase-check` in
     the bucket whose state it encrypts: JSON,
     `{kdf: "pbkdf2-sha256", iterations, salt, key}`, the key 32 bytes
     PBKDF2-HMAC-SHA256 derives from the passphrase over the salt, salt and
     key in hex. It is written with 600,000 iterations and read with its
     own count, from 100,000 to 10,000,000, so a reader of the object
     cannot cheaply try passphrases. A check of the earlier form, an HMAC,
     is refused, saying to delete it and run bootstrap with the passphrase
     set.
   - A first run writes the check with a conditional write
     (`If-None-Match: *`) and reads it back. When another bootstrap wrote
     one first for another passphrase, it refuses, saying to run again
     with the passphrase the other printed, and prints none it generated.
     A first run with a passphrase in the shell takes that one.
   - The check is written before a generated passphrase is printed, and a
     bootstrap with nowhere to print one (`BootstrapRequest.Reveal`)
     refuses before it makes one.
   - The bootstrap's own passphrase costs a rerun one more variable to
     set, and keeps the CI's tokens out of reach of every CI job: the
     deployer's and the preview's tokens read every bucket's objects, the
     bootstrap bucket's among them, but hold neither its passphrase nor
     any way to derive it.
4. finds the account's Secrets Store, or creates it: the one the values'
   `secretsStoreId` names, which must exist, else the one named
   `default_secrets_store`, else the account's only one; with several and
   none of those, it refuses and says to set `secretsStoreId`. It creates
   `default_secrets_store`, the name the dashboard gives an account's
   first;
5. applies the bootstrap graph in Pulumi project `<stack>-bootstrap`, a
   stack per account, kept in the bootstrap bucket under the bootstrap's
   passphrase:
   - **`<stack>-deployer`**, an `accountToken` with `Workers Scripts
     Write`, `D1 Write`, `Workers R2 Storage Write`, `Secrets Store Write`
     and `Account API Tokens Write` on the account, and `Workers Routes
     Write` and `DNS Write` on every zone of the account. Bucket edges
     mint tokens, so the deployer, like gcp's, can grant itself more.
   - **`<stack>-planner`**, an `accountToken` with `Workers Scripts Read`,
     `D1 Read`, `Secrets Store Read` and `Account API Tokens Read` on the
     account, `Workers Routes Read` and `DNS Read` on every zone, and
     `Workers R2 Storage Bucket Item Write` on the state bucket alone,
     `com.cloudflare.edge.r2.bucket.<accountId>_default_superschematic-state`,
     since a preview takes the stack's lock. It holds no account-wide R2
     group: `Workers R2 Storage Read` reads every bucket's objects, the
     bootstrap bucket's among them.
   - **`<stack>-preview`**, an `accountToken` for a parameterized
     environment's preview job, which deploys and destroys its members:
     `Workers Scripts Write`, `D1 Write`, `Workers R2 Storage Write` (a
     member makes its own buckets) and `Account API Tokens Write` (a
     member's bucket edges mint tokens) and `Secrets Store Read` on the
     account, and `Workers Routes Write` and `DNS Write` on every zone. It
     writes no Secrets Store value, and it can be revoked alone. The graph
     is one per account, so its permissions cannot depend on which
     environment bootstraps it.
   - All three reach every zone of the account rather than each
     environment's: the graph is one per account, and two environments of
     one account may hold their domains in different zones, which a
     per-environment list would swap at each bootstrap.
   - Permission group ids are read from the API before the graph renders,
     by name, preferring the group of the policy's scope; a name the API
     does not list is refused. The golden holds fixed ids.
6. with `--github`, sets each token the environment's jobs read and the
   state's passphrase as the workflow's secrets with `gh secret set`, at
   the scopes the CI seam names: a plain environment's planner's and
   deployer's, a parameterized one's preview's alone. It creates the deploy
   job's GitHub environment first when it is missing (`gh api --method
   PUT`), since a secret of a missing environment cannot be set. It reads
   the tokens' values from the bootstrap graph's state through
   `registry.SecretOutputReader`, a provisioner's optional read of a secret
   output, which the Pulumi provisioner implements over `stack export
   --show-secrets`. Without `gh` on PATH, signed in, it prints the
   commands and each token once, to `BootstrapRequest.Reveal`, and the
   passphrase not at all. Without `--github` it touches no token and says
   how to set them. The bootstrap's passphrase is never set anywhere.
7. returns `workersSubdomain`, from `GET /accounts/{id}/workers/subdomain`,
   and `secretsStoreId` beside `accountId`. An account without a
   workers.dev subdomain is told to make one in the dashboard; bootstrap
   does not choose it.

**CI.** `TargetSpec.CI` returns kind `cloudflare-api-token`, whose fields
`token` and `passphrase` name GitHub secrets, and `environment`, set for a
deploy job's, the GitHub environment that holds them. Every name ends with
`_<STACK>_<ENV>`, the stack's and the environment's names in upper case,
their words joined by underscores, so two stacks of one repository, on one
account or on two, never overwrite each other's:

| Job | Token secret | Passphrase secret |
| --- | --- | --- |
| A plain environment's deploy job | `CLOUDFLARE_DEPLOYER_TOKEN_<STACK>_<ENV>`, the deployer's, a secret of the GitHub environment named for it | `PULUMI_CONFIG_PASSPHRASE_<STACK>_<ENV>`, in the same GitHub environment |
| A plan job | `CLOUDFLARE_PLANNER_TOKEN_<STACK>_<ENV>`, the planner's, a repository secret | `PULUMI_CONFIG_PASSPHRASE_<STACK>_<ENV>`, a repository secret |
| A preview job | `CLOUDFLARE_PREVIEW_TOKEN_<STACK>_<ENV>`, the preview's, a repository secret | `PULUMI_CONFIG_PASSPHRASE_<STACK>_<ENV>`, a repository secret |

The `github` renderer learns the kind and writes `CLOUDFLARE_API_TOKEN`
and `PULUMI_CONFIG_PASSPHRASE` from those secrets into the `env` of the
steps that run `superschematic stack plan`, `deploy` or `destroy`, and of
no other step: not the job's, where a pull request's `bun install` would
run its packages' scripts with them. D1's migrations run within `stack
deploy`. There is no action and no `id-token: write`; the renderer
refuses a field that is no secret's name. The `prepare` job, with no
token, sets up Bun, installs the workspace and runs `bundle.ts` for each
server, job or worker whose artifact is a bundle, as for a site, and the
deploy and preview jobs take the bundles it made with `--prepared` and
run neither (section 11.3; D47, amended). With a D1
database, they also install `superschematic-migrate` from the release,
its own tarball beside the CLI's, checked against `SHA256SUMS`: the
target's runner is a `registry.DeployingMachineMigrations`, so
`CIEnvironment.Migrate` is set for an environment that holds a database.
`check` runs `bun bundle.ts --check` in the
package of each server, job or worker some environment places on a
bundle platform, after its type-check (level 2). A plan job's credentials decrypt the state, and so the edges'
private keys in it, as `planner` does on gcp through the KMS key, so they
are as sensitive as those keys.

### 18.4 Secrets

The secret store keeps values in the Secrets Store the environment's
`secretsStoreId` names, one secret per secret identity per environment,
`<Stack>-<Environment>-<Type>-<FIELD>` (`cloudflare.SecretName`), which a
parameterized environment's members share:
- **`Set`** creates or updates the secret, created with the `workers`
  scope. It needs no deploy first, since a secret exists apart from any
  Worker, but it needs bootstrap's `secretsStoreId`.
- **`Exists` and `List`** read names, never values; `List` reads the
  environment's names with one search.
- **`Get`** refuses: the Secrets Store gives a value to a Worker alone,
  and no cloudflare environment has a platform credential to read.

Section 4.2 says a cloud target's secret is a graph node without a value.
On Cloudflare a secret does not exist without a value, so it is no node.
The deploy still needs a value for each secret before the rollout, and
asks for or names the missing ones as before. At run time the Workers
entry awaits each secret binding's `get()` once per isolate, so a new
value reaches each isolate when it starts, and every isolate after the
next deploy.

### 18.5 Bundles and the Workers entrypoint

**Build.** A platform says what a deployable's artifact is:
`PlatformSpec.Artifact` is `image`, the default, or `bundle`, and
resolution records it as the deployable's `artifact` in
`environment.json`. For each deployable whose artifact is a bundle, the
deploy and `stack build`:
1. run one frozen `bun install` at the output root, shared with the
   sites' builds, or `bun install --no-save` where the output root holds
   a partial workspace (section 8.6);
2. run `bun bundle.ts <dir>` in the deployable's package,
   `server/<stack>/<deployable>/`, `<dir>` being a new, empty directory;
3. digest `<dir>` as a site's output is digested, and record each file's
   SHA-256;
4. publish through `TargetSpec.Bundles` when the digest is not the one the
   manifest records, before the deploy's first step.

A bundle is built on every deploy, as a site is, and its digest decides
whether anything goes up. A `bundle.ts` that fails stops the deploy before
any step, and a deployable with no `bundle.ts` keeps the manifest's
bundle, as one with no Dockerfile keeps its image.

**Pin and place.** The platform names each file's path relative to the
program as `ir.BundlePath`, `artifacts/<deployable>/{bundle-digest}/<file>`,
and its hash as `ir.BundleFileToken`, `{bundle-sha256:<file>}`.
`PinBundles` replaces both in the deployable's own nodes, as `PinSites`
replaces `{site-digest}`, and refuses a token of a file the bundle does not
hold. After `Render` and before every `Plan`, `Apply` or `Destroy`, the
core places each pinned bundle's files at
`<program>/artifacts/<deployable>/<hex>/`, in place of what `artifacts/`
held. It copies files it just built, or fetches them through the store's
`registry.ArtifactFetcher` and checks them against the digest, as for a
plan in CI, a `--bundle` rollback, a `--no-build` deploy or a destroy. A
store that fetches writes each file back executable when it was published
so, since the digest covers the bit. `stack plan` builds nothing: it
fetches the manifest's bundles, or those `--bundle` names, and lists a
deployable with none as having no bundle yet. `stack outputs` pins the
manifest's bundles with the hashes it records, and fetches nothing. A site
publisher that is an `ArtifactFetcher` gets the same placement for each
site's files, at `artifacts/<site>/<hex>/`; gcp's is not one, and places
nothing.

The manifest records `bundles` beside `images` and `sites`: each bundle's
digest and the SHA-256 of each of its files. `stack build` prints each as
a `--bundle <deployable>=sha256:<hex>` flag, which `stack deploy` and
`stack plan` take.

**`bundle.ts`** (generated) calls `Bun.build` with:
- `entrypoints: ['fetch.ts']`, or `['scheduled.ts']` for a job, named
  `main.js`;
- `target: 'browser'`, `format: 'esm'`, and `conditions: ['workerd',
  'worker', 'browser']`, which select superscalar's `workerd` build;
- `minify`, a `linked` source map, `main.js.map`, which `main.js` names in
  its `sourceMappingURL` comment, and `external: ['cloudflare:*',
  'node:*']`: Bun's browser target swaps a `node:` module that only its own
  name keeps external for an empty one, so `node:async_hooks` stays an
  import through the wider pattern, and every other `node:` import is
  refused below;
- `external: ['*.wasm']`, with superscalar's `superscalar_wasm_bg.wasm`
  copied beside the bundle under its own name, which the bundle imports
  as `./superscalar_wasm_bg.wasm`. superscalar's `workerd` build imports
  it as a `WebAssembly.Module`, since workerd refuses to compile
  WebAssembly from bytes. Every Worker that imports the HTTP runtime's
  main entry carries it, since the runtime's parameter decoding parses
  through superscalar. A Worker that needs one carries, the same way, the
  behaviors' core (D103), the version graph's core (D138) and the formula
  evaluator's engine (#1314). Any other WebAssembly module is refused;
- `define`, which turns Bun's global into a marker, so a use of it can be
  found in `main.js`; a `typeof` test of it passes;
- `metafile`, which names each module's imports.

The output is `main.js`, `main.js.map`, `superscalar_wasm_bg.wasm` and
those other modules, the names the platform lists, and bundle.ts prints
each one's size. It
rewrites the source map's `sources` relative to the server's package: Bun
names them relative to the output directory, which a deploy makes anew,
so the same code would otherwise get a new digest on every deploy. Every
bundle fails on a `node:` import but `node:async_hooks`, a `bun:` import, another `.wasm`, a use of
Bun's global, a `workerd` build of one of them not resolving, or a file
beside these. It reads the imports from the build's metafile, not the
bundle's text: Bun's browser target replaces a `node:` module with a
polyfill or an empty one, so `node:fs` leaves no trace in the output.
`runtime/http/typescript/scripts/workers-check.mjs` checks the runtime's
own entries that way, `./workers-telemetry` among them. With `--check`, it writes to a temporary directory
and removes it.

The package also holds `workers.d.ts`, which declares the
`cloudflare:workers` module `fetch.ts` imports, since TypeScript takes an
ambient module only from a file with no import, and its `tsconfig.json`
type-checks `fetch.ts` with it. The server generator refuses a server or
a job on a bundle platform whose database lists postgres first, which a
Worker reaches through no D1 binding, and a worker on one always. A
job's package gets `scheduled.ts` in
place of `fetch.ts` (section 18.9).

**`fetch.ts`** (generated) imports `env` from `cloudflare:workers`, which
`workers.d.ts` declares, and its helpers from the runtime's `./workers`
entry:
- **At module scope**, it reads each API's config through
  `loadEnvConfig(stackEnvOf(env))`, the string bindings alone
  (`@superschematic/http-runtime/workers`). A refused
  config throws there, so Cloudflare refuses the version's upload and the
  rollout step fails, naming each variable: the twin of a server that
  refuses to start. An API whose config has a `Secret<T>` field is not
  read there: a Secrets Store secret is read only within a request, and
  `loadEnvConfig` reads every field, so its config loads on the isolate's
  first request.
- **On the first request of an isolate**, and again after a failure, it:
  - loads each API's config from `stackEnvOf(env)`, or, when a config has
    a `Secret<T>` field, from `stackEnvWithSecrets(env, names)`, which
    awaits each secret binding the configs name once per isolate and
    again after a failed `get()`;
  - takes each D1, R2 and service binding by the name its value gives,
    with `binding(env, name, kind)`, which refuses a missing binding or
    one of another kind by its name;
  - builds one SDK client per callee, with `fetch` through the service
    binding (`serviceFetch`) and `serviceCredentialFor` the signed token;
  - builds each `Bucket` over its R2 binding (`openR2Bucket`);
  - builds `Deps` with the logger and calls `create(deps)`, and
    `authenticate(deps)` where a route needs an end user;
  - mounts each `buildRouter` on one Hono app, with `authenticateService`
    where an API has a service clause;
  - adds the site CORS handler, `notFoundHandler`, `errorHandler`,
    `/healthz`, and `/readyz`, which pings each D1 with `SELECT 1` within
    two seconds.
- **Every request** goes to `app.fetch(request, { requestIP })`, whose
  `requestIP` reads `CF-Connecting-IP` in the shape of Bun's
  `server.requestIP`, so the runtime keys rate limits by the client.

`perIsolate(build)` is the lazy builder: it builds on the first request,
shares the build with every request while it runs and after, and builds
again on the next request after a build that failed. A request whose build
fails is answered 503, `{"status":"unavailable"}`, and the failure logged.
A derived value with no binding, as when an environment places a callee
where the Worker binds nothing, fails the build, naming the field.

Per isolate it caches config strings, binding objects, SDK clients, the
service authenticator with its keys, the credential sources with their
tokens and `CryptoKey`s, the Hono app, and what `create` returned. None
of these holds a request's I/O. An implementation that keeps a `Response`,
a stream or a fetch in flight across requests fails on Workers. In-memory
state belongs to one isolate, and Cloudflare runs many and drops them at
will: the storefront's carts live per isolate there.

Logs are `createLogger`'s JSON lines on `console.log`, which Workers Logs
reads. A server needs no `nodejs_compat`. Rate limits are per isolate.

**Traces** (D67, D64 amended). `fetch.ts` and `scheduled.ts` call the
runtime's `startWorkersTelemetry(env, { service, stack, kind, logger })`
from `./workers-telemetry` at module scope, so an `OTEL_` binding the
runtime refuses fails the version's upload. Export is off unless an
endpoint binding names a collector, which the environment's `telemetry`
sets (section 18.1); off, every hook only calls through. On:
- the context of a request's span reaches the calls its code makes
  through `AsyncLocalStorage`, `node:async_hooks`, which workerd gives
  under the `nodejs_als` compatibility flag without the rest of Node:
  every server's and job's version names it, whatever the environment
  exports, since the bundle is one for every environment. workerd gives
  `node:` modules with no flag from compatibility date 2026-08-04, the
  pinned date among them; the flag keeps a server whose settings name an
  earlier date running;
- the server's Hono app runs the middleware first, a server span per
  request but the probes; each client's transport, a service binding's or
  the in-process app's, is traced, a client span that carries
  `traceparent` and records `url.full` with no userinfo, query or
  fragment; and a job's try runs its method in a span named after
  its `@job` class;
- an isolate may not run I/O outside a request, so nothing exports on a
  timer: ended spans wait in the isolate, at most 2048, and `flush()`
  sends them in one OTLP/HTTP protobuf export, which `fetch.ts` hands to
  each request's `waitUntil`, and a scheduled run and a Workflow's step
  await at their end. The runtime posts the body itself, built by
  OpenTelemetry's serializer, since OpenTelemetry's browser exporter sends
  with `fetch` options workerd refuses.

The bindings follow OpenTelemetry's variables as on Bun, with the same
refusals, and a member of `OTEL_RESOURCE_ATTRIBUTES` or of a headers
variable without `=` is refused too, naming the variable but not a
headers variable's member. A headers variable may be a Secrets Store
secret binding, as the environment's `telemetry.headersSecret` binds
`OTEL_EXPORTER_OTLP_HEADERS` (section 8.11, #644): it is read at the
first flush, once per isolate and again after a read that failed, and a
read that fails, or a value with a member without `=`, drops that flush's
spans with a warning.
There is no drain: Cloudflare finishes requests in flight on a new
deployment.

**Size.** superscalar's WebAssembly module is 2.2 MB, 661 KB gzipped, in
its size-optimized build; a small Worker's upload is about 2.2 MB, 685 KB
gzipped. Cloudflare's script limit is 64 MiB on both plans, with no
compressed limit, since September 2026. Every Worker, servers and jobs
alike, carries its own copy. acme-shop's storefront uploads `main.js`,
113 KB (36 KB gzipped), its source map, 563 KB (124 KB), and the module,
2.2 MB (662 KB): 2.9 MB, 822 KB gzipped. OpenTelemetry's SDK, which every
bundle carries since `./workers-telemetry` (D64, amended), took `main.js`
to 162 KiB and its source map to 904 KiB. Instantiation takes tens of milliseconds
against the one-second startup limit, and the first parse of a phone
number or URL costs about 80 ms once. The deploy logs each version's
`startupTimeMs`.

### 18.6 Databases on D1, and migrations

A TypeScript API's `Deps.db` is typed by its database's DB service's
first dialect, which the generator reads from that service's config
(postgres when the build has none):
- `postgres` gives the `pg` Pool, as today;
- `sqlite` gives `SqlDatabase`, the runtime's copy of D1's interface
  (`prepare(sql).bind(…).first/all/run/raw`, `batch`, `exec`), from the
  runtime's `./d1` entry. The API's package then peers on no `pg`.

The API's database field in `config.ts` is a `DatabaseConnection` for a
sqlite-first database, since a Worker reads it as a D1 binding, and
`Database` otherwise.

A D1 binding provides `SqlDatabase` on Workers, and `openSqlite(path)` over
`bun:sqlite` provides it under `stack dev`. A server's `fetch.ts` takes
each sqlite-first database with `d1Database`: the d1 binding its field's
`d1.binding` names, through `binding(env, name, 'd1')`, refusing a
connection string or a Cloud SQL configuration, which a Worker cannot
reach; `/readyz` pings each with `./d1`'s `ping`. A Workers server whose
API's database lists postgres first opens it through a Hyperdrive binding
(below, D92). The generated `main.ts`, and a
job's, open a sqlite-first database with `openDatabase`: it reads the
field's `url`, a `sqlite:` URL, takes the file's path from it with
`sqliteFile` (`./sqlite`), and opens it at once. It refuses a D1 binding,
which only a Worker reaches, a Cloud SQL configuration and any other
scheme, naming the variable and never the URL. `/readyz` pings the
database with `./d1`'s `ping`, the shutdown closes it, and the server's
package depends on `pg` only for a Postgres database. Placeholders are `?` and
`?N`, which both read. D1 has no interactive transaction, and `batch` is
atomic. `openSqlite` keeps D1's behaviors that an implementation could
come to rely on: foreign keys on, a boolean bound as 1 or 0, `bind`
throwing D1's `D1_TYPE_ERROR` for `undefined` (which `bun:sqlite` would
bind as NULL) or any other value D1 refuses, a BLOB read back as an
`Array` of its bytes rather than `bun:sqlite`'s `Uint8Array`, `batch` in
one transaction, `exec` running a script one line per statement, and
each run's `changes`, `last_row_id` and duration in its `meta`. `ping`,
in the same `./d1` entry, answers `/readyz`, and `connectPostgres`
refuses a D1 connection.

Resolution refuses (`unrealizable`), on each sql edge:
- a TypeScript server, job or worker whose database resolves to another
  dialect than its DB service's first, since its `Deps.db` would be the
  wrong client;
- a Rust one whose database resolves to another dialect than its DB
  service's first, as a TypeScript one's: its `Deps.db` is a pool for
  `postgres` and the HTTP runtime's SQLite file for `sqlite` (D116);
- a Go server or job whose database resolves to another dialect than its
  DB service's first, as a TypeScript one's: its `Deps.DB` is the Go
  ORM's `Database` over a pool for `postgres` and its `SQLiteDatabase`
  over the file for `sqlite`, both a `DatabaseInterface`, which the
  entrypoint opens with the HTTP runtime's `sqlitefile` (D116);
- a Go worker whose database resolves to `sqlite`, since it claims its
  queue on Postgres alone.

A Rust server on a SQLite file serves its table operations from the Rust
repositories on SQLite, a table that composes behaviors among them: its
rows are written through the behaviors' core by the adapter's `sqlite`
module, which the database's Rust types bind (D103, D116). Its behavior operations run
through the same module in a transaction of the file's writing
connection, and its jobs and workers open the file too: a worker, a
`@worker`'s and a `@behaviorWorker`'s alike, is drained on connections of
its own (section 8.8). A Rust API over the user model keeps its users,
their sessions and their API keys in the runtime's identity store on the
file (D50, D116): its server's entrypoint builds the store with the API
crate's `identity::store_on_file`, on a connection of the store's own to
the file, since one of its transactions holds its connection across its
statements, where the file's handle lends its writer to one piece of work
at a time. The file is in write-ahead logging, so the store's reads never
wait, and its writes take their turn with the file's writer, up to the
busy timeout. The build refuses, by name, what it does not run
there yet: a worker whose queue's message SQLite has no storage for, and
a Rust deriver or app.

acme-shop's `shop-db` lists `postgres` first, so nothing of it changes;
its `shop-wishlist-db` lists `sqlite` first, for `wishlist-stack`'s
`shop-wishlist`, on a SQLite file in `Dev` and on D1 in `Staging`. An
identity store over SQLite is not built, so a TypeScript API over the user
model whose database lists sqlite first is refused wherever it runs (D50),
and a worker's queue on SQLite is refused already (section 8.8). The
generator refuses both as well, for a build that resolves no environment.

A target may name a database platform per dialect,
`TargetSpec.DatabasePlatforms`. A database that no settings platform
places, and whose DB services all list one dialect first, goes on that
dialect's platform; any other goes on the target's database platform.
`local` names `local.sqlite` for `sqlite` (section 18.13). `cloudflare`
names `cloudflare.hyperdrive` for `postgres` (below, D92) and places every
other database on `cloudflare.d1`, whose one dialect is `sqlite`, so a
database there whose DB service lists no sqlite is refused.
`Finalize` checks that each platform named for a dialect runs it.

On D1 each hosted DB schema is a `d1Database` node, `<database>.d1.<db>`,
named `<stack>-<env>-<db>` in kebab case (`cloudflare.D1Name`), with each
parameter's name and value after it in a member of a parameterized
environment, so each environment and each member migrates databases of
its own.

The target's migration runner (`TargetSpec.Migrations`) works on the
deploying machine:
- it finds `superschematic-migrate` at `SUPERSCHEMATIC_MIGRATE`, else on
  `PATH`, as the local target does. `PrepareMigrations` refuses a run
  without it, or without `CLOUDFLARE_API_TOKEN`, before the deploy
  changes anything. The runner is a `registry.PrivilegelessMigrations`,
  so a deploy whose databases' connecting servers alone changed, which
  hands it phases with no steps, does not ask for either;
- it reads each database's uuid from the outputs of the graph the deploy
  applied, through `MigrationRequest.Outputs`, which the deploy reads
  from the provisioner: the node's `uuid`, which a Worker's `d1` binding
  references too, else its `id`, the same uuid, which the program
  exports for every node, for a database no Worker binds. Nothing is
  looked up by name;
- it writes a job document in a temporary directory, whose databases have
  `databaseUrl: d1://<accountId>/<uuid>` and no privileges, writes the
  plans beside it, and runs `superschematic-migrate job --job <path>` with
  the run's `CLOUDFLARE_API_TOKEN`. The runner's output reaches the
  deploy's log, and the directory goes when the phase ends.

D1 has no roles: every Worker bound to a database reads and writes all of
it, the runner's state tables included. So a job gives no privileges, and
a phase whose plans have no steps, which the deploy hands the runner only
because a database's servers changed, does nothing. The D1 driver's lease
(D27, amended) keeps two deploys apart. Before the first D1 deploy,
`TestRealD1` must pass against a real database, which also verifies D27
amended's REST batch assumption.

**What a real D1 run needs.** No test calls Cloudflare. `TestRealD1`
(`runtime/migrate/go`) runs against a scratch D1 database, whose tables
it drops first:
- `SUPERSCHEMATIC_MIGRATE_TEST_D1_URL=d1://<account id>/<database uuid>`,
  a database made for it (`wrangler d1 create` or the dashboard);
- `CLOUDFLARE_API_TOKEN`, a token with `D1 Write` (Account, D1, Edit) on
  that account;
- `cd runtime/migrate/go && go test -run TestRealD1 -v .`.

A deploy to a real account needs, in the deploying shell, the account's
id in the environment's values, the token and passphrase of section 18.3
(the bootstrap's `deployer`, or an engineer's token with `Workers Scripts
Write`, `D1 Write`, `Workers R2 Storage Write`, `Secrets Store Write` and
`Account API Tokens Write`), `superschematic-migrate` on `PATH` or at
`SUPERSCHEMATIC_MIGRATE`, the Pulumi CLI the provisioner pins, and Bun.

**Databases on Hyperdrive (D92).** A database whose DB services list
postgres first is on `cloudflare.hyperdrive`: a database of a Postgres
outside Cloudflare, Neon, Supabase, Cloud SQL or the person's own, which
Workers reach through a Hyperdrive config, a pool Cloudflare keeps near
the database. The config holds the origin's password, which Cloudflare
never returns, so it lives outside the graph as a secret's value does: the
person makes it once per environment, caching off, and names its id in the
database's settings, `hyperdrive`; `caching: true` allows a config that
caches reads. The platform lowers to no node, refuses a missing id with
the `wrangler hyperdrive create` that makes one, a parameterized
environment, whose members would share the origin, and a database that
hosts two DB services, which one config cannot reach.

A sql edge from a server, a job or a worker derives
`hyperdrive: {binding, config}` (`ir.HyperdriveConnection`), the variables
`<FIELD>_HYPERDRIVE_BINDING` and `<FIELD>_HYPERDRIVE_CONFIG`, which only a
Worker reads (Go and Rust refuse them), and the version's `hyperdrive`
binding of the config's id. The API's `Deps.db` is a `pg` Pool and its
`Deps.orm` the generated repositories, unchanged: the runtime's
`./hyperdrive` entry gives a `HyperdrivePool`, whose queries run on a pool
of the current scope, which `withHyperdrive` opens per request and per
firing over the binding's `connectionString` and ends after it, since a
Worker may not use one request's socket in another. The bundle keeps
node-postgres's Node modules as `node:` imports, which workerd gives with
no flag from 2026-08-04; a version under an earlier compatibility date
names `nodejs_compat`.

The migration runner migrates the origin from the deploying machine. It
reads the connection string from the shell's `HYPERDRIVE_ORIGIN_<DB>`,
which `PrepareMigrations` refuses a run without, reads the config
(`GET /accounts/<id>/hyperdrive/configs/<id>`, `Hyperdrive Read`), and
refuses an origin whose host, port, database or user is not the config's,
and a config that caches without `caching: true`. It writes each plan to a
file readable by its owner alone and runs `superschematic-migrate apply
--plan <file> --phase <phase>`, the connection string in `DATABASE_URL`
alone, so no file and no argument holds the password. The plan creates
pgvector's extension for a vector column (D84), as the origin's user,
which Neon, Supabase and Cloud SQL let a database's owner do. The CI
identity names `env.HYPERDRIVE_ORIGIN_<DB>`, which the deploy job reads
from the secret `HYPERDRIVE_ORIGIN_<DB>_<STACK>_<ENV>`, and `stack
bootstrap --github` sets that secret from the shell. The deployer's token
holds `Hyperdrive Read`. `stack destroy` leaves the config and the origin.

The target's queue runner (`TargetSpec.Queues`, section 8.8, D96) reaches
the origin the same way, through the same code (`reachOrigin`): it reads
the connection string from `HYPERDRIVE_ORIGIN_<DB>`, refusing a shell
without it with the variable's name and the config whose host, port,
database and user it must match, reads the config with the shell's token
and refuses an origin that is not the config's, writes the queue document
to a file readable by its owner alone and runs `superschematic-migrate
queue --queue <file>`, the connection string in `DATABASE_URL` alone. The
runner prints the result, which the command reads and no log holds; the
log names the database, host, port and user. It does not refuse a config
that caches reads, which the operation does not read through. A queue on
D1 is refused: no worker claims there, and the core refuses a queue on
SQLite before it reaches the runner.

An API over the user model whose authDb is on Hyperdrive is served on
Workers (`PlatformSpec.IdentityDatabases`, beside `NoIdentity`, which
still refuses one whose authDb is elsewhere): `fetch.ts` builds its
identity store over the database's pool, so it runs per request as the
ORM does, and reads its identity config from the string bindings. A
Worker's `node:crypto` has no argon2, so the runtime's `password.ts`
takes its own argon2id (`identity/argon2.ts`), in TypeScript, which writes
`node:crypto`'s keys for the same inputs; at the default cost it takes
about 120 ms of CPU and 19 MiB, which it keeps for the next hash.

### 18.7 Buckets on R2

The runtime's `./r2` entry implements D54's `Bucket`:
- **Objects** are put, got, deleted and listed through the binding. A
  stream is read whole before it is put, since R2 takes a stream only
  when it knows its length, and a delete asks for the object's head
  first, since R2's delete answers alike whether or not it was there.
- **`signedUrl`** presigns a V4 query-string URL for
  `https://<account>.r2.cloudflarestorage.com/<bucket>/<object>`, or
  `https://<account>.<jurisdiction>.r2.cloudflarestorage.com/...` for a
  bucket in a jurisdiction, with
  WebCrypto HMAC, for at most seven days. The access key is the edge's
  token id, and the secret is the hex SHA-256 of the token's value, which
  the runtime computes once.

Unlike gcp, the field carries a credential, since a workload on Workers
has no identity to sign with. D54 refused credentials in the field only
because gcp's workload identity makes them unnecessary. The token member
is flagged secret, so it reaches the Worker as a `secret_text` binding.
`buckets-never-public` refuses an `r2ManagedDomain` or an `r2CustomDomain`
on a Bucket service's bucket, whether it names the bucket by the node's
output or by its name. A browser's PUT to a signed URL needs the
bucket's CORS, which the bucket's `cors` setting gives it, as on gcp
(D148, section 8.9).

The `cloudflare.r2` platform (D64, amended):
- **Settings** are `locationHint`, the region R2 places the bucket in
  when it creates it, `storageClass`, `Standard` or `InfrequentAccess`
  for new objects, `deleteAfterDays`, as gcp's, `cors`, as gcp's (D148),
  and `jurisdiction`, `eu`
  or `fedramp`, where R2 keeps the bucket's data (D64, amended): the
  bucket, its lifecycle and its CORS rules name it, the edge's token names the bucket's
  objects under it, and the R2 credential names it (`<FIELD>_R2_JURISDICTION`),
  so the runtime signs URLs for the jurisdiction's S3 host,
  `<account>.<jurisdiction>.r2.cloudflarestorage.com`. A jurisdiction beside
  a location hint is refused. A bucket's jurisdiction does not change in
  place: the provider replaces the bucket, which `stack plan` lists as a
  `replace`, and R2 deletes only an empty bucket, so the replace of one
  that holds objects stops the deploy with both buckets kept; the hazard
  gate covers migration plans alone and does not stop on it first. There
  is no `versioning`, which R2 lacks.
- **The token's permission group** is Workers R2 Storage Bucket Item
  Write, `2efd5506f9c8494dacb1fa10a3e7d5b6`, the id Cloudflare publishes
  for every account. Resolution calls nothing, so the connector names the
  id; bootstrap, which lists the account's groups, refuses an
  environment with a bucket edge when the account does not list that id
  under that name. The deployer creates the token with its Account API
  Tokens Write.
- **A destroy.** The provider deletes only an empty bucket. The target's
  `PreDestroy` lists and deletes every object of each of a parameterized
  member's own buckets through R2's S3 API with the run's token before
  the provisioner destroys the member; a bucket that is gone is empty.
  Any other environment's bucket keeps its objects, and its destroy
  fails on one that holds some, as gcp's does. A bucket in a jurisdiction
  is emptied at its jurisdiction's S3 host.

### 18.8 Sites on Workers static assets

The `cloudflare.sites` platform gives each site a Worker named as a
server's is (`workerNodes`), which serves the build's files as static
assets. Its version holds:
- `assets.directory` set to `artifacts/<site>/{site-digest}`, pinned and
  placed as a bundle's files are;
- `assets.config` with `htmlHandling: "none"`, so a path names a file
  exactly, `notFoundHandling: "none"`, so a path that names no file runs
  the script, and `runWorkerFirst: ["/__superschematic/*"]`, so the
  config's path is the script's even when a build holds a file there, as
  `stack dev`'s file server answers it first;
- an `assets` binding, `ASSETS`;
- `SITE_CONFIG`, a `plain_text` binding with the JSON of section 8.10,
  `{"apis":{"<API>":{"url":"<public address>"}}}`, whose values are each
  API's public address, composed on this target from names alone: a
  string, or a concatenation with the environment's parameters, whose
  values are safe in a JSON string;
- `SITE_FALLBACK`, the fallback's path in the build, when set;
- `site.js`, a script module the extension embeds, the same bytes in
  every release, inline as the module's `contentBase64`: a few hundred
  bytes need no placement beside the program.

A site with an origin (D91) also holds:
- `SITE_ORIGIN`, a `plain_text` binding with a JSON list of the APIs of
  its origin, each with its path and either `binding`, the name of a
  service binding to the API's Worker, `SITE_API_<API>`, which the
  version holds beside it and the site edge derives, or, for a server of
  another provider, `url`, its public address;
- each API's path, and every path under it, in `runWorkerFirst`;
- a `worker` node that depends on each Worker it binds, so a destroy
  removes the site first.

For a request under an API's path, with any method, the script forwards
it, the path with the prefix taken off and the query kept, through the
binding on a URL with the browser's host, or to the public address, with
`X-Forwarded-Host`, `-Proto`, `-Prefix` and `-For` set, and puts the
prefix back on a redirect within the API's routes, as `stack dev`'s proxy
does. The API's Worker needs no workers.dev or custom domain of its own:
the binding admits the site's Worker, which carries the browser's request
and no service credential. A Workers route on the zone was not taken: it
needs a zone, so no workers.dev, and the API would see its prefix.

An API over the user model whose authDb is on Hyperdrive (section 18.6,
D92) signs the page in on the site's origin with the identity runtime's
defaults: its Worker sees the site's host, so the cross-origin check
passes a same-origin login, and the `__Host-session` cookie, with no
`Domain`, is the site's host's alone; no CORS, trusted origin or cookie
domain is set. `TestTypeScriptHyperdriveUnderWorkerd` runs the site's
script in front of such an API under the pinned workerd.

Cloudflare runs the script only when no file matches, and first under
`/__superschematic/` and each API's path. For a GET or a HEAD it answers
`/__superschematic/config.json` with `SITE_CONFIG`, `application/json`
and `no-store`; a directory with its `index.html`, which it asks `ASSETS`
for, since `htmlHandling: "none"` serves `/` nothing; and any other path
with the fallback's bytes and headers at 200, or 404 without a fallback.
Any other method gets 405. The runtime's pinned workerd runs it, beside a
stand-in for the assets, in `extensions/cloudflare`'s tests.

The `Sites` seam (`siteStore`) keeps a build's files in the state bucket
under `superschematic/sites/<stack>/<site>/<hex>/`, each with its SHA-256
and mode and a marker written last, as the bundle store keeps a bundle's,
and puts nothing for a digest whose marker is there. As an
`ArtifactFetcher` it writes them back, checked, so the deploy places
them beside the program for a plan, a `--site` rollback or a `--no-build`
deploy; a deploy that built them places them from the build. It writes
no config, since the graph carries it. A site is always exposed: under a
domain at a `workersCustomDomain`, `<site>.<domain>`, in the exposure
step, and otherwise at workers.dev, which needs bootstrap's
`workersSubdomain`; its public address is its origin in the CORS field of
each API it calls. Files are served with Cloudflare's asset caching,
which revalidates each by its ETag; D55's year-long `immutable` for
content-hashed names is not given here.

### 18.9 Jobs on Cron Triggers

The `cloudflare.cron` platform gives each TypeScript job a Worker named
as a server's is (`workerNodes`, workers.dev off, Workers Logs on
unless `logs: false`), whose version runs the job's bundle
(`bundleVersion`), and, for a schedule the environment runs, a
`workersCronTrigger`, `<job>.schedule`, on the Worker once its deployment
is there. A job with no schedule, or one its environment turns off, or a
member of a parameterized environment that turns none on, has the Worker
and no trigger. A job's edges are its API's: `cloudflare.cron-workers`,
`cloudflare.cron-r2` and `cloudflare.cron-d1` derive them with the
server's connectors, whose values read nothing of the caller's platform,
so a job gets a key of its own for each callee, which the callee's
callers field admits, and a token of its own for each bucket; its
`worker` node depends on each Worker it binds, as a server's does.

The server generator writes `scheduled.ts`, `bundle.ts` and
`workers.d.ts` in the job's package beside `main.ts`, which `stack dev`
still runs; `bundle.ts` bundles `scheduled.ts` as it bundles a server's
`fetch.ts`. `scheduled.ts` reads its API's config from the string
bindings at module scope, unless the config has a `Secret<T>` field, so a
refused config fails the upload. Its `scheduled` handler runs up to one
try and one per retry, one after the other, as `stack dev` does. Each try:
- builds `Deps` as a server's `fetch.ts` does, with no identity, callers
  or CORS: the config, through `loadBackgroundEnvConfig` where the API has
  a callers field, its secrets awaited once per isolate, a client per
  callee through its service binding, even of an API the job's API
  serves, since a job has no app to call in process, a handle per bucket
  over its R2 binding, and a sqlite-first database through its d1
  binding;
- calls `createJobs(deps)`, then the job's method with a signal that
  aborts at the job's timeout, and fails when the signal aborts first;
- logs `job started`, with the cron and the try, then `job done` or
  `job failed` with how long it took.

It throws after the last failure, so Cloudflare records the run as
failed. The timeout and the retries are the `@job`'s, the same in every
environment, so the build writes them into `scheduled.ts`. A try that
times out cannot be stopped: its method may run on beside the next try,
until the run ends.

A schedule runs in UTC, so a job with another `timeZone` and a schedule
is refused, since daylight saving moves an offset. Cloudflare stops a
Cron Trigger's run after 15 minutes of wall time on both plans
(`MaxScheduledRunSeconds`, from the Duration table of the Workers limits,
read on 2026-10-20), and every try runs within that one run, so a job
whose timeout times its tries exceeds 15 minutes is refused: ten minutes,
the default timeout, leaves no room for a retry. CPU time is limited
apart, 30 seconds by default, and `cpuMs` raises `limits.cpuMs` to 5
minutes. Cloudflare starts a run at each firing, as Cloud Run does.

**A run on demand** (D52 and D64, amended). Cloudflare has no call that
fires a deployed Worker's scheduled handler, and a job's Worker has no
public address to call, so every job's Worker is also a Workflow,
`<job>.workflow`, named as the Worker, of the class `JobRun`, which
`scheduled.ts` exports, on the Worker once its deployment is there. The
target's job runner, its `Jobs` seam, runs the job once for `stack run`
and for a job that runs on every deploy:
1. it starts an instance of the Workflow through Cloudflare's API
   (`POST /accounts/<id>/workflows/<name>/instances`) with the run's
   token, which `Workers Scripts Write` covers, its payload
   `{"bundle": "<hex>"}`, the bundle the deploy manifest records;
2. the instance's run checks, in a step of its own, that the payload names
   a digest and that it is the version's `SUPERSCHEMATIC_BUNDLE` binding,
   which the deploy pins, and fails for good (`NonRetryableError`) naming
   both when they differ: a deploy under way, or a version made outside
   one, as gcp's runner refuses an image the manifest does not record.
   Cloudflare keeps the step's result, so an instance a deploy interrupts
   is not checked again against the next bundle;
3. it runs the job's tries within one step, which retries nothing itself
   and may take every try's timeout and a minute, as a firing runs them,
   each logged to Workers Logs;
4. the runner reads the instance every two seconds until it is
   `complete`, `errored` or `terminated`, and returns the error the run
   threw, which names the job and its last try's error, as gcp's runner
   returns the last try's from Cloud Logging. A Workflow that is not
   there says to deploy first;
5. it waits at most every try's timeout, a minute for the step and five
   minutes queued, and gives up on an instance that stays paused or
   unknown for 30 reads or whose reads keep failing: then, and when the
   run is cancelled, it terminates the instance
   (`PATCH .../instances/<id>/status`) and says so.

The Workflow is named as the Worker, with the stack and the environment,
since a Workflow's PUT is an upsert that would repoint another stack's.

A Workflow runs the Worker's current deployment, so a run takes the
version the last rollout deployed; the bundle check makes a run that
would take another one fail rather than run it.

**Queue workers on Cron Triggers (D92).** A worker's claim loop runs as
long as its process (D53), and a Worker runs per request or per firing, so
`cloudflare.drainer` runs a TypeScript worker as a Worker that a Cron
Trigger fires every minute by default, or at the interval set by the
worker's `tick` setting (with `cloudflare.drainerTick` as an
environment-wide default, up to `1h`). Its bundle is built from the
generated `drain.ts`, whose `scheduled` handler builds the API's `Deps`,
the database through Hyperdrive (or D1), and runs `runFiring` for a
window, `WORKER_DRAIN_SECONDS`, 50 seconds (or what `cpuMs` leaves after
the grace) unless the worker's `drainSeconds` says otherwise, then stops
as a worker stops at SIGTERM: it claims no more, lets its running handlers
finish within the `@worker`'s grace and gives back the rest. When the
effective tick is longer than `1m`, `WORKER_TICK_SECONDS` and
`WORKER_SELF_WAKE` are bound alongside a service binding to the worker's
own wake relay: quiet Cron firings exit immediately when empty (letting
external Postgres databases such as Neon scale to zero), `QUEUE_WAKES`
entries expand their `horizonMs` to match the target worker's tick, and a
firing that leaves a backlog or observes a delayed message, retry, or
deadline due before the next cron schedules a one-shot continuation run
through its self-wake relay. The queue is its database table,
so the outbox, keys, serialization, backoff, retention and dead messages
are D53's, D68's and D80's. `WORKER_CONCURRENCY` is how many messages a
firing handles at a time. A worker on more than one instance (#670) runs
that many claim loops at each firing: the version binds `WORKER_INSTANCES`
and, as a lengthened tick's does, `WORKER_SELF_WAKE` and a service binding
to its own wake relay, and the `scheduled` handler first creates a run of
the worker's Workflow per instance past its own (the runtime's
`fanOutFiring`), each due at the firing's scheduled time and named
`firing-<second>-<n>`, so a firing Cloudflare retries starts none twice.
Each run is a drain as a wake's is: an invocation of its own, with its own
CPU time and its own connections, that stops once the queue held and found
nothing for a while, so a quiet queue keeps one claim loop for the window,
not each. Claims that overlap are what a wake's run and a firing already
make, and a claim takes a message once. The platform refuses more than 25
instances (`MaxDrainerInstances`: each holds up to four connections through
Hyperdrive), an instance range (`maxInstances` over `instances`: its
claim loops already exit on an empty queue, so `instances` is the most it
runs, and only gcp's worker pools scale with a queue's depth, #688), and a
window and grace over the firing's CPU time;
`instances: 0` leaves the Worker with no trigger. A Go or Rust worker is
refused.

### 18.10 Service auth on Workers

Admission is the service binding: a Worker that is not exposed has no
route, so only a Worker holding a binding to it reaches it. Identity is
D37's signed token. The connector reuses the generic connector's edge key
(a `tls:index/privateKey:PrivateKey` node per edge, D63) and its callee
issuer: issuer and subject are the caller's deployable, the audience the
callee's, EdDSA, at most 300 seconds. The private key's PEM reaches the
caller as a `secret_text` binding through the secret flag. The value lives
in Pulumi's state, encrypted with the passphrase, and never in the
program. This settles section 9.9's Workers question: callers sign
key-pair tokens, and no runtime reads `ctx.props`.

The connector is `cloudflare.workers-workers`, between two Workers. The
core registers the key and rotation nodes' types with the generic
connector, so the extension pins no `tls` or `time` type, and a
distribution pins the providers for the provisioner as it does for the
generic connector (`stack.GenericKeyProviderVersion`,
`stack.GenericRotationProviderVersion`). Each edge has its own two
rotating key slots (section 9.2), which two edges from one caller to two
APIs of one callee share, as the generic connector's do. `fetch.ts` builds each client over the binding its
endpoint names (`serviceFetch`) with the credential's token source
(`serviceCredentialFor`). A call to an API the server serves itself has
no binding to name: its endpoint is the server's own address with no
credential, and `fetch.ts` hands each request to the app it has built,
as a loopback call does on the other targets.

### 18.11 DNS and exposure

Exposure is a `workersCustomDomain` for `<label>.<domain>`, the label the
deployable's name with a suffix under a parameter (or, when the deployable
sets `subdomain` on `cloudflare.workers`, `cloudflare.container`,
`cloudflare.container-app`, or `cloudflare.sites`, those label(s) suffixed
under a parameter, or the apex `<domain>` when `subdomain: ""`, refused when
not exposed or when the environment sets no domain), in the exposure step, with no `zoneId`: Cloudflare finds the zone by the hostname within
the account, writes the record and issues the certificate, so the Workers
and site platforms return no `Records` and the DNS platform writes nothing
for them. The rule `domain-on-cloudflare` refuses an environment with a
domain whose DNS platform is not `cloudflare`, a manual one included.
Whether the token reaches the zone only Cloudflare knows, so a deploy
finds that out. On this target the DNS platform names no credential: the
run's token carries the zone. Without a domain, an exposed Worker turns on workers.dev,
at `https://<name>.<workersSubdomain>.workers.dev`, its Worker's name,
`<stack>-<env>-<deployable>`; an environment that
records no `workersSubdomain` is refused until bootstrap records it.

### 18.12 Resource graph and provider

The pin grows by `worker`, `workerVersion`, `workersDeployment`,
`workersCustomDomain`, `workersCronTrigger`, `d1Database`, `r2Bucket`,
`r2BucketLifecycle`, `r2BucketCors` (D148) and `accountToken`, written by `go run ./internal/tools/providerschemas` in
`extensions/cloudflare`. `accountToken` is pinned, for bootstrap's graph
and the bucket edges' tokens; each platform pins its own types as it
comes, and the R2 platform has pinned `r2Bucket`, `r2BucketLifecycle` and `r2BucketCors`.
pulumi-cloudflare's bridge
metadata lists a single nested attribute's list fields with no element,
which `pintool` reads, so the token's `condition.requestIp.ins` pins as
Terraform's `in`. The `tls` provider's pin comes with the generic
connector. `hyperdriveConfig` is not pinned: a Hyperdrive config is the
person's, outside the graph, and a version's `hyperdrive` binding is
`workerVersion`'s (D92). No provider node exists: every node names `accountId`, and the
provider reads the token from the run's environment.

### 18.13 Local development

A stack with a cloudflare environment keeps a `Dev` on the `local` target:
- servers run on Bun from `main.ts`;
- a sqlite-first database is a file under the environment's state
  directory, which the runner migrates from the same SQLite plan and the
  server opens with `openSqlite`. The target places it on `local.sqlite`
  (`TargetSpec.DatabasePlatforms`), whose lowering is a
  `local:sqlite/database:Database` node per hosted DB schema,
  `databases/<database>.sqlite` under the state directory, and no
  container. `local.process-sqlite` and `local.job-sqlite` derive the
  edge's `url` as a reference to the node's `url` output,
  `sqlite:<absolute path>`, which only the provisioner knows, since the
  state directory is the machine's; the migration runner and the
  runtime's `sqliteFile` both read it as the path. The provisioner creates
  the file empty, readable by its owner alone, with no Docker; plans its
  migration from the model the runner reports at that URL to the SQLite
  model `stack dev` writes, and applies it, expand and contract back to
  back; and resolves the URL into each server's and job's environment.
  `stack dev`'s summary names the file's URL. Destroy keeps the file, as
  it keeps the containers' data, and `--remove-data` removes it with its
  journal files. A Go or Rust API is refused on it (section 18.6);
- buckets stay on the storage emulator through the same `Bucket`
  interface;
- calls travel over loopback with signed tokens.

`stack dev` does not run the Workers entry and its bindings. `check`
bundles them for `workerd` on every pull request, and superschematic's
runtime tests run fixture bundles under the `workerd` binary.

### 18.14 Policy rules

- **`nothing-public-unless-exposed`** refuses, for a deployable that is
  not exposed, or for no deployable, a Worker that does not turn
  workers.dev off, one that does not turn its preview URLs off, which
  reach each version at workers.dev, one with no `subdomain` at all,
  which leaves both to Cloudflare's defaults, a `workersCustomDomain` or a
  `workersRoute`; and all of them for a job's Worker, even one marked
  exposed. A site is always exposed, so its
  Worker's workers.dev and custom domain pass.
- **`buckets-never-public`** refuses an r2.dev managed domain
  (`r2ManagedDomain`) or a custom domain (`r2CustomDomain`) on a Bucket
  service's bucket, for any deployable: a bucket is never exposed
  (section 18.7).
- **`domain-on-cloudflare`** is in section 18.11.

### 18.15 Not built

- Hyperdrive to a Cloud SQL database the gcp target places, and any
  mixing of targets in one environment: a Postgres on Hyperdrive is the
  person's own, and so is its Hyperdrive config (section 18.6, D92). A
  site's Worker forwards an API of its origin on another provider to its
  public address (D91), which resolves and renders, but no environment
  gives two targets' values, which a mixed deploy still needs (section
  6.2).
- A Hyperdrive deploy that has reached Cloudflare: the platform, the
  drainer, the runner's origin check and the CI secret are proven against
  the pins, a fake account and a stand-in `superschematic-migrate`, and
  the bundles under workerd over a hyperdrive binding to a local
  Postgres; `stack queue` runs the real runner on a local Postgres as the
  origin, behind a fake account's config (D96).
- An identity API on Workers that has reached Cloudflare. It is built
  over Hyperdrive (section 18.6, D92) and over D1 (#670), and its cookie
  session on a site's origin through the site's Worker (section 18.8,
  D91) is proven under the pinned workerd.
- A D1 deploy that has reached Cloudflare: the platform, the runner and
  the D1 driver are proven against the pins, a fake account and the fake
  D1, and `TestRealD1` has not run yet. acme-shop's `wishlist-stack` is
  the API that run is for: its `Dev` runs under `stack dev`, its bundle
  under workerd over a stand-in of the d1 binding, and its second
  version, `testdata/wishlist-v2`, migrates a SQLite file across both
  phases; its README lists the live run's steps.
- `immutable` caching for a site's hashed files.
- A memory store from a Cloudflare Container. Workers, Cron jobs and
  drainers reach `cloudflare.memorystore`, a SQLite-backed Durable Object
  per key or channel behind a Worker of the store's own (#652), which
  also holds the rate limits the isolates share; no container connector
  reaches it.

Built so far: the target's values, state with a deploy lock per run,
secrets, bootstrap and CI identity, and the Workers platform for
TypeScript servers, its bundle store in R2, `fetch.ts` and `bundle.ts`,
and the CI's bundle check; calls between Workers through service
bindings, and within one Worker in process with its loopback credential;
buckets on R2 with their
tokens, their policy and the emptying of a member's buckets before its
destroy; databases on D1, a Worker's d1 binding and their migrations
from the deploying machine; the Cron platform for TypeScript jobs and
`scheduled.ts`, with each job's Workflow and the job runner over it for
`stack run` and a job on every deploy; trace export on Workers; buckets
in a jurisdiction; and the site platform, its embedded script and its site
store in R2; databases on a Postgres outside Cloudflare through
Hyperdrive, their migrations on the origin, and queue workers under Cron
Triggers (D92), on Postgres or on D1, up to 25 claim loops a firing
(#670); `stack queue` on the origin (D96); apps in Cloudflare Containers
(`cloudflare.container-app`, #654); a collector's headers from a secret
(#644); a bucket's CORS; the identity store on D1 and per-API Hyperdrive
configs (#670); memory stores on Durable Objects (#652); all proven
offline (D64, amended). No Worker has deployed.

Milestone 7's second target is done when acme-shop's storefront has run
live on Workers (workers.dev, then a domain, through the SDK, with a
rollback and a destroy), and a D1-backed TypeScript API, acme-shop's
`wishlist-stack`, has run live (expand, rollout, contract). Buckets,
sites and cron jobs, built beside them, have not run live either.

## 19. The embedded target

An environment on the `embedded` target is one binary a person installs
(D116): every server and worker of the environment in one process, each
database a SQLite file under one data directory, and the site's built
files compiled into the binary. The target is `extensions/embedded`'s. It registers no
provisioner, no state and no deploy seam: what it makes is a file, and it
rolls nothing out.

### 19.1 What resolves

| Platform | Places |
|---|---|
| `embedded.process` | a Rust server, inside the binary |
| `embedded.worker` | a Rust worker, inside the binary; the registry holds a platform to one deployable kind, so a worker has a platform beside the server's |
| `embedded.sqlite` | a database whose DB services list `sqlite`: a file per hosted DB schema, `databases/<database>.sqlite` under the data directory, as `stack dev` lays them out |
| `embedded.memorystore` | a memory store, in process (`InProcessMemoryStore`, D75) |
| `embedded.directory` | a bucket, a directory `buckets/<bucket>` under the data directory, which the binary creates as it starts and opens with the HTTP runtime's local provider, its crate built with `bucket-local` (#1088) |
| `embedded.assets` | the site, whose origin serves each API of the binary under `/api/<service>` (D91) |

Resolution refuses the rest by name: a Go or a TypeScript server, by the
languages `embedded.process` runs; a database with no sqlite dialect, by
the dialects `embedded.sqlite` runs; a job, a deriver and an app, each
with the target's reason
(`TargetSpec.Unplaced`); and, by the target's policy rules, a domain, a
parameterized environment, a deployable a settings platform places
outside the binary, more than one instance of a worker, and a second
site. The environment's one value is `port`, the port the binary listens
on when `PORT` is unset, 8080 without it.

The process platforms declare `ir.ArtifactBinary`: a deployable on one
runs inside its environment's binary, and a deploy builds, pins and
records nothing for it. `ir.ResolvedEnvironment.IsBinary` reports such an
environment, and every stack command but `stack build` and `stack dev`
refuses it, naming `stack build`.

An http edge between two servers of the binary derives the callee's path
on the binary's origin, which is never dialed, and gives the callee the
caller as an issuer whose key is the caller's loopback key (section 9.9),
which the process generates as it starts. A site edge derives the API's
path on the site's own origin.

### 19.2 The crate

The stack's build writes the environment's crate at
`<output-root>/embedded/<stack>/<environment>/`, a member of the output
root's Cargo workspace beside the servers' crates (section 8.6): a
library and a short `main.rs` over it.

The library's `Embedded::open` takes the data directory. It migrates each
database's file (section 19.3), sets each variable the environment binds
that the process's environment leaves unset, and each database field to
its file, loads each API's `EnvConfig`, opens each file once for every
API on it, in WAL mode with one writing connection, builds each API's
`Deps` and calls its `create`. `Embedded::handle` takes a request it
holds whole and answers a whole response: a request under
`/api/<service>` by that API's `Api::handle`, with the prefix taken off,
and any other path from the site: the file the path names, `index.html`
for a directory, the site's config at `/__superschematic/config.json`
with each API's URL on the origin the request named, and the site's
fallback for a path that names no file. A file's ETag is its digest.
`Embedded::close` lets go of every API and file. A project whose process
is its own links the library and none of `main.rs`.

`Embedded::workers` are the environment's workers that run, a `@worker`
or a `@behaviorWorker` of an API of the binary, each its queues over the
file the binary opened (the HTTP runtime's `SqliteWorker`). A `@worker`'s
method is the implementation's, from `create_workers` with Deps of its
own; a behavior worker's queues are the ones the API crate's behaviors
module builds. `Worker::drain` takes a connection of the worker's own
(`Worker::connect`), the time and a limit, claims and runs what is due,
and answers how many messages it ran and when the next falls due. It
reads no clock and starts no task, so a host with no async runtime calls
it on a thread of its own and sleeps until that time, or until
`Worker::wake` says the process committed a write to the file.
`Worker::run` is the loop over it on tokio, on as many connections as the
environment gives the worker concurrency.

`main.rs` serves `handle` through axum. It listens on `127.0.0.1` at
`$PORT`; `--listen <address>[:<port>]` names another address;
`--every-interface` listens on every interface, and an unspecified
address without it is refused. `--data <directory>` names the data
directory, `data` under the working directory without it. A request's
body is read up to 2 MiB.
It runs each worker's loop beside the server; once the server has
stopped, the workers claim no more and let their running drains finish
for each one's grace.

A call from one API of the binary to another is its SDK's, over the HTTP
runtime's `in_process::transport`, which hands the request to the
callee's `handle`. A client of an API whose operations have a service
clause signs with the loopback key of the caller's server, and the
callee's service authenticator accepts the loopback issuer of each server
that calls it, so the clause holds as it does between two servers.

An API whose MCP endpoint runs a tool that asks is built with its router
options, whose confirmation key its config holds (D93).

An API over the user model (D50) keeps its users, their sessions and
their API keys in the runtime's identity store on the database's file:
the library builds one store per such database, on a connection of its
own to the file, by the API crate's `identity::store_on_file`, and each
API's identity service over it, with the config its identity config
field holds. `embedded.process` binds that field to a session cookie
without `Secure`, since the binary serves plain HTTP on the machine it is
installed on, unless the environment sets it; the binary carries the
bound value, and the process's environment overrides it. The identity
tables are in the database's plan, so the start migrates them with the
rest.

### 19.3 Plans a binary carries

`superschematic stack build <environment>` builds the stack and every
service it reaches, runs the site's build, plans each database, writes
the plans and the site's files into the crate's `carried/` directory and
`src/carried.rs`, builds the crate with `cargo build --release --locked`
in the output root's workspace, and prints the binary's path, alone, on
its standard output.

A plan is the step from the model the last recorded plan ends at, or an
empty database, to the model the schema declares on SQLite. With
`--release` the step is recorded in the Stack service's directory, at
`plans/<environment>/<db>/<number>.json`, numbered from `0001`, to
commit; a release refuses a step with a hazard of a `--fail-on` class
that no `--allow` names, and records nothing. Without `--release` the
binary carries the step and nothing is recorded. Either way the binary
carries every recorded plan, in order.

A recorded plan is never changed: an install may have applied it. Every
build of the stack reads the chain and refuses a file that is no plan's,
a gap in the numbers, a plan whose hash is not its content's, a first
plan that does not start from an empty database and a plan that does not
start where the one before it ends. The generated CI's `check` refuses a
recorded plan git does not track and one that differs from what is
committed, and compiles the environment's crate.

As it starts, the library takes each file to the model the carried plans
end at with `superschematic-migrate`'s `start` (`runtime/migrate/rust`):
a file at that model needs nothing; an empty file starts from the first
plan; a file at a model a carried plan starts from goes forward plan by
plan, expand and contract back to back, with a copy of the file made
before a chain with a contract step; any other file stops the start and
is not changed. A binary built by cargo alone carries no plan, and
refuses to start, naming `stack build`.

A database's settings may name one adoption, `adoption: { model, check
}`: the file of a model document, from the Stack service's directory, as
`superschematic migrate plan --dialect sqlite --from-database <file>
--print-model` prints one, and a statement that answers one row holding
1. The library records the model as applied on a file with tables, no
migration state and that answer, once, and runs the chain from it. The
first release of a database with an adoption records two plans: one from
an empty database to the adoption's model, so a new install builds what a
file built by hand holds, and the step from it to the schema's model.

### 19.4 Local development

`stack dev` runs the environment as the one process it is. It migrates
each file under the environment's state directory as the local target
does (section 8.3): it asks `superschematic-migrate` for the model the
file recorded, plans from it to the schema's model and applies both
phases back to back. Then it builds the binary as a build that is no
release, whose carried plans end at the schema's model, and runs it at
the environment's port until Ctrl-C.

### 19.5 Not built

- A memory store on the runtime's in-process store, a bucket on a local
  directory, and a job in the process.
- An operation that is `@manualRouteRegistration`: `handle` routes none,
  and the build names each.
- A route's own body limit, rate limit and timeout, which are the
  host's: `main.rs` holds every request to one body limit.
- Installing the binary as a service, signing it and updating it.

---

## 20. Private overlay networks and Cloudflare Containers

A stack may declare one or more private overlay networks with `@network({ members, peers })` to connect managed cloud deployables with unmanaged external hosts (for example, an office Mac Mini running a local bridge service).

### 20.1 Provider-agnostic model and compatibility checks

- Each `@environment` attaches networks through a `networks: [...]` array. Multiple networks—using the same provider or different providers (`local`, `tailscale`, or future VPN/VPC extensions)—may coexist in one environment.
- Each compute `PlatformSpec` declares the `NetworkModes` it supports (`sidecar`, `in-container`, `local`, `host`), and each `NetworkPlatformSpec` declares the modes it implements. Resolution intersects the two offline and fails with `unrealizable` when empty—refusing `cloudflare.workers` with a recommendation to switch to `cloudflare.container`.
- External peer endpoints are bound into ordinary `@envVars` fields via `{ peer: { network, peer, port } }`. Resolution allocates deterministic loopback forward ports (`18000+`) and companion health ports (`19000+`), and requires `minInstances >= 1` whenever an external peer or private network member initiates inbound calls to a serverless cloud deployable.

### 20.2 Platform-managed Tailscale (`extensions/tailscale`) and `superschematic-net-tailscale`

- `stack bootstrap <environment>` invokes each network platform's `NetworkBootstrapper`. For `tailscale`, it provisions an isolated tailnet via the Tailscale Tailnets API (or uses a dedicated pre-created `tailnetId`), stores the single-tailnet-scoped OAuth credentials in the target's `SecretStore`, and records `tailnetId` back into `stack.schema.ts`.
- Lowering emits an explicit `pulumi:providers:tailscale` instance configured via secret Pulumi config variables (`ir.Config`), `tailscale:index/acl:Acl`, `tailscale:index/dnsPreferences:DnsPreferences`, `tailscale:index/tailnetSettings:TailnetSettings`, and least-privilege per-member workload auth: on GCP Cloud Run platforms (which expose `PlatformSpec.WorkloadIdentity` for their service account's `uniqueId`), `authMode: "auto"` (default) emits `tailscale:index/federatedIdentity:FederatedIdentity` with `authMode: "gcp-wif"` and `SUPERSCHEMATIC_TS_WIF_CLIENT_ID`—storing zero static Tailscale workload secrets in Secret Manager; on platforms without GCP WIF (such as Cloudflare Containers) or when `authMode: "oauth"` is requested, it emits `tailscale:index/oauthClient:OauthClient` whose `key` output stays encrypted in Pulumi state and is materialized via `secret_text` bindings or Secret Manager. Host-mode members (`NetworkModeHost`) run directly on their already-onboarded peer host, inherit `tag:peer-<host>`, and mint neither a federated identity nor an OAuth client.
- `cmd/superschematic-net-tailscale` is a standalone zero-VM `tsnet` companion binary published alongside every release as platform tarballs and a multi-arch (`linux/amd64`, `linux/arm64`) OCI image at `ghcr.io/parable-work/superschematic-net-tailscale:v<version>` (version-tracked by `scripts/bump_version.py`, with build provenance attestation), run as a Cloud Run sidecar container (`net-<network>`, ordered via `startupProbe` + `dependsOns`, with zero ingress ports enforced by `PolicyNothingPublic`) or as the PID 1 `--exec` wrapper inside Cloudflare Containers.
- `superschematic stack network join|status|revoke` delegates through `registry.PeerManager` to mint single-use tag-scoped auth keys with OS-specific onboarding instructions (appending `--ssh` when `peer.ssh` is enabled), inspect live connectivity, and revoke compromised external peer devices.

### 20.3 Cloudflare Containers (`cloudflare.container` and `cloudflare.container-worker`)

- `cloudflare.container` (`DeployableServer`) and `cloudflare.container-worker` (`DeployableWorker`) run Go, TypeScript, or Rust Linux OCI images (`ArtifactImage`) backed by an embedded Durable Object Worker shim (`container-proxy.js`), declaring `containers: [{ className: "AppContainer" }]` and declarative `exports: { AppContainer: { type: "durable-object", storage: "sqlite" } }` on `cloudflare:index/workerVersion:WorkerVersion`.
- `TargetSpec.Builder` builds the OCI image, injects the `in-container` network companion wrapper stage when attached to a private network, pushes to `registry.cloudflare.com`, pins `CONTAINER_IMAGE` to an immutable digest, and syncs the Container Application via Cloudflare's REST API.

### 20.4 Managed BYO hosts (`tailscale.host`, `tailscale.host-worker`) and private `EdgeHTTP` (`network.http`)

- `ir.ArtifactHost` (`"host"`) and `ir.NetworkModeHost` (`"host"`) model deployables installed directly onto an onboarded BYO machine without marking the environment as an embedded single-binary target (`HasImage() == false`, `InBinary() == false`, `HasHost() == true`).
- `tailscale.host` (`DeployableServer`) and `tailscale.host-worker` (`DeployableWorker`) refuse public exposure (`Exposed == true`), validate `os` / `serviceManager` compatibility (`macos`+`launchd`, `linux`+`systemd`) and peer `ssh: true` opt-in, emit zero fake Pulumi resources, populate `ir.ResolvedDeployable.Host`, and register `PlatformSpec.HostDeployer` + `PlatformSpec.PrivateEndpoint`.
- When two deployables on different providers share an enabled private overlay network (and have no native same-provider connector), `EdgeHTTP` resolution routes privately via the core `network.http` connector (`ConnectorSpec.PrivateNetwork`), emitting a per-edge Ed25519 `tls:index/privateKey:PrivateKey`, wiring deterministic loopback forwards for sidecar/in-container callers or direct MagicDNS addresses for host callers, and updating the callee's `Inbound.FromMembers` and Tailscale ACL grants without requiring public exposure.
- During `stackdeploy.Deploy`, `StepRollout` invokes `HostDeployer.DeployHost` in each host deployable's exact topological wave (after `StepInfrastructure` applies ACLs, SSH rules, and Ed25519 keys), resolving `Secret<T>` from `SecretStore` and secret outputs via `SecretOutputReader`, uploading a mode-`0600` POSIX env file and `0700` exec wrapper over `tailscale ssh` (keeping secrets out of `launchd` plists, `systemd` units, `environment.json`, `Pulumi.yaml`, and logs), flipping the release symlink atomically, checking `/healthz` with automatic rollback on failure, and recording the immutable release digest in `Manifest.Hosts`. `stackdeploy.Destroy` uninstalls managed host services before tearing down network ACLs, and `superschematic stack host status|logs|restart|uninstall` exposes day-2 operations over `HostDeployer`.

## 21. The kubernetes target

`extensions/kubernetes` registers the `kubernetes` target (#634): the
Kubernetes server platform of section 6.8, which the GKE and hosted
Kubernetes targets share, its http connector, and the cluster-CA trust
section 9.9 left open. It places servers, apps, jobs, workers and
derivers (section 21.2), applied by the `pulumi` provisioner over the operator's
kubeconfig, every node typed by the Pulumi `kubernetes` provider at
pulumi-kubernetes 4.35.1, whose
schemas the extension pins (`extensions/kubernetes/schemas`). The provider
is native, not bridged from Terraform, so its pin fetches `schema.json`
alone and its types record no Terraform mapping (`providerschema.Pin.Native`,
section 6.4). Kubernetes' schemas give a property as a union of a string
and an enum of strings, so a pinned type's Pulumi `oneOf` is JSON Schema's
`anyOf`, whose alternatives may overlap.

### 21.1 What the engineer enters

```ts
@environment({
  target: "kubernetes",
  values: {
    namespace: "shop-staging",
    imageRepository: "ghcr.io/acme",
    serviceAccountIssuer: "https://kubernetes.default.svc.cluster.local",
  },
})
```

- `namespace`, where every resource lands. The cluster's operator creates
  it, with the deployer's RBAC scoped to it.
- `imageRepository`, the registry path a server's or an app's image goes
  under, `<imageRepository>/<stack>/<deployable>`, which the deploy pins to a digest
  as the gcp target's is (section 11.2).
- `serviceAccountIssuer`, the `iss` of the cluster's service account
  tokens, its `--service-account-issuer`: `https://kubernetes.default.svc.cluster.local`
  on kubeadm and kind, `https://container.googleapis.com/v1/projects/<p>/locations/<l>/clusters/<c>`
  on GKE, the `oidc.eks` URL on EKS. `kubectl get --raw
  /.well-known/openid-configuration` prints it. It is a value, not looked
  up, so resolution stays offline.
- `jwksUrl`, optional: where callees fetch the issuer's keys (section 21.4).
- `clusterDomain`, optional: the cluster's DNS domain, `cluster.local`.

A server's settings are `replicas` (1), `cpu` (its request, `500m`),
`memory` (requested and limited, `512Mi`) and `serviceAccountAnnotations`,
through which a cloud's workload identity binds its ServiceAccount to a
cloud account (`iam.gke.io/gcp-service-account`, `eks.amazonaws.com/role-arn`).
An app's are a server's. A job's, a worker's and a deriver's are the same but `replicas`: a job
runs one pod a run, and a worker's or a deriver's `instances` are the
core's settings (section 8.8).

### 21.2 Realization

A server is named after its deployable (`shop-api`, `shop-api-pr` and the
`pr` under a parameter) and lowers to:

- a ServiceAccount of that name, the identity its pods run as;
- a Deployment of its image, the container's port 8080 named `http` and in
  `PORT`, the entrypoint's `/readyz` as its startup and readiness probes
  and `/healthz` as its liveness probe (section 8.1). Its config is its
  environment: a literal as its value, a parameter as a reference, a
  derived field as one variable per member (section 3.4), a stack secret
  from the Kubernetes Secret `<stack>-<secret>` (`shop-payments-secrets-stripe-key`)
  under the key `value`, and a derived field's secret member, such as the
  generic connector's signing key (D63), from a Secret of the server's own
  whose `stringData` references the key node's output, its
  `resourceVersion` in a pod annotation so a new key rolls the pods out;
- a Service in front of its pods on port 80: ClusterIP, or LoadBalancer
  for an exposed server. Its address is `http://<name>.<namespace>.svc.<clusterDomain>`;
- a NetworkPolicy that admits no peer to its pods, or every peer for an
  exposed server.

An app (`kubernetes.app`, D78) lowers as a server does, named after its
deployable (`shop-stock-backoffice`), with one difference: its program
owns every route and answers neither `/readyz` nor `/healthz`, so its
probes ask what it declares (#654). With `@app({ readiness })`, a GET of
that path is its startup and readiness probes, so a pod takes traffic
once its program says it is ready and leaves its Service while it says
otherwise; with none, each is a TCP connection to its port. Its liveness
probe is a TCP connection either way: a program may answer its readiness
path with 503 while a database it reaches is down, and the kubelet would
restart a pod that only waits for it. Cloud Run takes no TCP liveness
probe, so an app has none there (section 8.6). An
app the environment turns off lowers to nothing, as on Cloudflare, and
has no address; its edges still derive its endpoint and its callee's
entry, but no NetworkPolicy, since no pod of it runs. Its http edges are
its API's, through `kubernetes.app-deployment`, so the callee's callers
field names it by its own ServiceAccount beside its API's server. No
deployable calls an app, so no edge admits a peer to it.

What serves no HTTP is named after its deployable as a server is, and
has the server's ServiceAccount and pod template, with its API's config,
secrets and projected tokens, but no Service, no port and no probe, since
its entrypoint serves none (sections 8.7 and 8.8), and a NetworkPolicy
that admits no peer:

- a job (`kubernetes.cronjob`, D52) is a CronJob. A schedule the
  environment runs is its `schedule`, in the job's `timeZone`; a job the
  environment runs on no schedule has a suspended CronJob whose schedule,
  February 31, never comes, which holds its pod template, its image
  pinned, for a run on demand, as the gcp target's Cloud Run job does.
  Each run is a Job whose `backoffLimit` is the job's retries, of pods
  that never restart in place (`restartPolicy: Never`), so each try is a
  pod of its own, whose `activeDeadlineSeconds` is the job's timeout:
  it bounds each try, as on Cloud Run. Runs may overlap
  (`concurrencyPolicy: Allow`), as a Cloud Scheduler job starts an
  execution whether or not the last one ended. A CronJob's name is at most
  52 characters, since each Job it starts takes its name and eleven more,
  so a longer job is refused;
- a worker (`kubernetes.worker`, D53) is a Deployment of its instances,
  none when the environment turns it off, so its messages wait and its
  image stays pinned, with `WORKER_CONCURRENCY` set to its concurrency
  and a `terminationGracePeriodSeconds` of its grace and ten seconds
  more, in which it gives back what its handlers did not finish;
- a deriver (`kubernetes.deriver`, D74) is a Deployment of its one
  instance, none when the environment turns it off, with
  `WORKER_CONCURRENCY` and its models and cost cap (#651).

Their http edges to servers are the server's (section 21.3), through
`kubernetes.cronjob-deployment`, `kubernetes.worker-deployment` and
`kubernetes.deriver-deployment`, so a callee's callers field names each by
its own ServiceAccount.

The ServiceAccount and the NetworkPolicies are infrastructure, so every
policy is in place before any rollout. The policy rule
`public-only-if-exposed` refuses a LoadBalancer or NodePort Service, a
Service with external IPs, or a NetworkPolicy rule that names no peer, on
behalf of a server or an app that is not exposed.

### 21.3 Edges

An http edge between two servers (`kubernetes.deployment-deployment`) has
the two layers of section 9.2:

- **Admission.** A NetworkPolicy, `<caller>.calls.<callee>`, admits the
  caller's pods to the callee's on port 8080. NetworkPolicies add up, so
  the callee's own, which admits nothing, and one per edge admit exactly
  its callers. A cluster whose network plugin does not enforce
  NetworkPolicies admits everything at this layer, and the application's
  check below still holds.
- **Identity.** The caller's derived value is the callee's address and a
  `token-file` credential, `/var/run/secrets/superschematic.dev/calls/<callee>/token`.
  The caller's Deployment mounts a projected service account token there,
  audience the callee's address, lifetime 600 seconds, the least
  Kubernetes issues; the kubelet replaces it at 80% of that, and the
  caller's source (Go `serviceauth.TokenFile`, TypeScript
  `tokenFileSource`, Rust `TokenFileSource`) reads it again each minute.
  Two edges to two APIs of one callee share the file. The callee's issuer
  is the cluster's: `serviceAccountIssuer`, the callee's address as the
  audience, RS256 and ES256 (a cluster signs with an RSA or a P-256 key),
  tokens of at most 600 seconds, and the caller by its service account,
  `system:serviceaccount:<namespace>:<caller>`, in `sub`.

A token's audience is the callee's address, a name resolution composes,
so the caller's volume and the callee's field both hold it, as the Cloud
Run audience is the service's resource name (section 9.2). A call within
one server stays on loopback with the server's own key, as on every
target.

### 21.4 The cluster's CA

The API server serves `/openid/v1/jwks` over TLS under the cluster's own
CA, which the runtimes' default clients do not trust, and only to an
authenticated caller: default RBAC (`system:service-account-issuer-discovery`)
lets every service account read it. Every pod already has both: the
kubelet mounts the pod's own token, audience the API server, and the
cluster's CA bundle at `/var/run/secrets/kubernetes.io/serviceaccount/`,
kept current as the cluster rotates them. So the callers field names
them, and the runtimes trust the CA for that one fetch:

- `ir.ServiceAuthIssuer` gains `jwksBearerTokenFile` and `jwksCaFile`,
  literal absolute paths, with `jwksUrl` alone. Their variables are
  `<field>_ISSUERS_<i>_JWKS_BEARER_TOKEN_FILE` and `_JWKS_CA_FILE`, which
  the Go, TypeScript and Rust callers readers read
  (`stackconfig_parity.json`) and `values-schema.json` lists.
- The connector writes `https://kubernetes.default.svc/openid/v1/jwks`,
  the pod's token file and its CA file, and the callee's pods set
  `automountServiceAccountToken: true`.
- Each runtime's default key fetch trusts the CA file's certificates in
  place of the system's roots, for that issuer's fetch alone, read again
  at each fetch, so a rotated CA is trusted at the next one: Go clones the
  verifier's `http.Client` with the file's pool as `RootCAs`; TypeScript
  passes it as Bun's `tls.ca`; Rust's `KeyFetcher::fetch_trusting`, which
  the `http-client` feature's `HttpFetcher` implements with
  `tls_certs_only`. A fetch that cannot trust the CA fails rather than fall
  back to the system's roots: Go with a client whose transport is no
  `*http.Transport`, Node.js's fetch, which takes no CA, and a Rust
  fetcher without `fetch_trusting`. The credential is then 503, as for a
  key endpoint that is down. A fetcher a deployment passes brings its own
  TLS (Go `WithFetcher`, TypeScript `fetchKeys`, which receives the CA).
- With `jwksUrl` set, the connector writes it and neither file: a public
  key set, such as GKE's `https://container.googleapis.com/v1/projects/<p>/locations/<l>/clusters/<c>/jwks`,
  needs the system's roots and no token.

Not taken:

- `SSL_CERT_FILE`, `SSL_CERT_DIR` or `NODE_EXTRA_CA_CERTS` on the callee's
  container. They trust the cluster's CA for every connection the process
  makes, replace the system's roots for some runtimes and not others, and
  do not reach Rust's platform verifier on macOS or Windows.
- The CA's PEM in the callers field. It is the cluster's, rotates without
  a deploy, and is already in every pod.
- The TokenReview API, which section 9.2 declined.

### 21.5 Not built

- **GKE specifics.** The GKE target of section 6.8: Cloud SQL through
  Workload Identity and the Cloud SQL proxy, Artifact Registry and Cloud
  Build as the builder, the cluster itself in bootstrap. The
  `serviceAccountAnnotations` setting and the public `jwksUrl` are the
  hooks it starts from.
- **Other kinds.** Databases (a cloud's managed Postgres or an in-cluster
  operator, with a connector per cloud), buckets, memory stores and
  sites. The target refuses each with its reason (`Unplaced`). A worker's
  queue and a deriver's tables are in its API's database, so until a
  database platform or a sql connector to another provider comes, a
  worker, a deriver, or an app whose API has a database, resolves only
  beside a database some other
  extension places with a connector from its platform, as the target's
  tests do; a job with no database resolves as it is.
- **Job runs.** A run on demand (`stack run`) and a run on every deploy
  (`onDeploy`) are the target's job runner, a deploy seam: a Job started
  from the CronJob's template (`kubectl create job --from=cronjob/<job>`),
  watched to its end, with its last pod's error.
- **Workers that drain or scale.** A worker in drain mode (D145), which
  runs as a job its wakes and its tick start, and one whose settings give
  it a range of instances, which a scaler moves with its queues' depth
  (D53, amended), are refused.
- **Exposure.** An exposed server's Service is a LoadBalancer and its
  public address none, since the load balancer's address is an output
  whose shape differs by cloud, so a site edge or a generic connector's
  edge to it does not resolve. An exposed server under a domain is
  refused, as is an exposed app: Ingress or Gateway, TLS certificates and
  DNS records come with it.
- **Deploy seams.** The target names none, so an environment resolves,
  checks offline and renders its Pulumi program (the pulumi extension's
  goldens `kubernetes-mesh-preview` and, with jobs, a worker and a
  deriver, `kubernetes-background-preview`), but `stack plan` and `stack
  deploy` refuse it, since it keeps no deploy state. What a deploy needs: a state
  store (a bucket of the cloud's, or the operator's Pulumi backend) with
  its lock and manifest, a secret store that writes each stack secret's
  Kubernetes Secret (the operator creates them meanwhile, with the
  namespace), a builder that pushes to `imageRepository` (`--image` pins
  each server meanwhile), bootstrap, a migration and jobs runner with the
  kinds that need them, and a CI identity, a workload identity federation
  per cloud, or the cluster's own OIDC issuer for a runner in it.
- **Mixed placements.** A sql or bucket edge from a Kubernetes server to
  another provider needs a connector that knows both.
- **Private networks.** A server or an app that joins one is refused.
- **Mesh identity.** A service mesh's mTLS identity remains section 9.9's
  open question.

## 22. The workerd target

`extensions/workerd` (#1086) runs a TypeScript stack on self-hosted
[workerd](https://workerd.dev/) with no Cloudflare account. Its platforms
are `workerd.server`, `workerd.d1` (sqlite-first databases),
`workerd.postgres` (postgres-first databases, reached over direct TCP
with `workersPostgresPool`, #1084), `workerd.r2`, `workerd.memorystore`
(the `MemoryStoreObject` SQLite Durable Object), `workerd.cron` (jobs),
`workerd.drainer` (workers) and `workerd.site`; servers, jobs and workers
are TypeScript only. Derivers and apps are `Unplaced`, each with the
platform to place it on in a mixed-provider environment.

The core's stack build writes the environment's bundle under
`<output-root>/workerd/<stack>/<environment>/`
(`internal/generator/servergen/workerd.go`): one composed Worker, whose
configuration is a `wrangler.jsonc`, or, with
`isolateMode: "multi-isolate"`, a `workerd.capnp` with a router isolate and
one isolate per server (`workerd_capnp.go`), each with `bundle.ts` and a Dockerfile over
`docker.io/cloudflare/workerd`. `bundle.ts` copies the WebAssembly modules
a server's Workers entrypoint imports beside its `main.js`, the ones its
Workers bundle carries (section 18.5), and `workerd.capnp` lists each as a
module of the server's isolate. A `Secret<T>` is a Secrets Store binding
`workerd` reads from `WORKERD_SECRET_<NAME>`.

The bundle holds what runs in it, and nothing of a deployable the
environment places on a managed host or on a guest provider (section 6.2):
no import, no variable, secret or binding, and no service binding to it.
Whatever runs that deployable ships it, and its values are not the
bundle's process's, which reads every server's config as it starts and
would exit without one. An environment that places everything elsewhere
has no bundle, and `stack dev` refuses to run it, naming where each
deployable is.

A call between two servers of the bundle, or from a job or worker of it,
stays in the process, in either `isolateMode`. The `workerd.server-server`
connector gives the caller's endpoint a service binding, named for the
endpoint's field, and `workerd` answers it:

- **Composed**, one Worker runs both ends, and `workerd` gives a Worker no
  service binding to itself: a `wrangler.jsonc` has no field for one, and a
  Worker's `fetch` may not connect to its own address. So `entrypoint.ts`
  adds each binding to the Worker's `env` as it loads, and its `fetch` is
  the called server's own handler.
- **Multi-isolate**, it is a service binding of the caller's isolate to the
  callee's.

The callee still verifies who calls, by a signed token in
`Service-Authorization` (D37), and never by the platform's word (D64). The
process makes the keys itself, as a server's loopback key is made (section
9.9), so no node, secret or file of the environment holds one, and a bundle
starts with nothing to set. `service-keys.js` (`stack/workerdconfig`) makes
an Ed25519 key for each caller the first time it is asked, since `workerd`
gives no random values while a module loads, and keeps it in memory: a
restart, and each process of a cluster, has keys of its own, which is
enough for a call that never leaves the process. A bundle has the module
when a server of it verifies a caller in it, behind the binding
`WORKERD_SERVICE_KEYS`, which the runtime's `./workers` entry asks:

- the caller's `workerdServiceCredential` for a token as itself, for the
  callee's name, good for five minutes;
- the callee's `workerdServiceKeys` for a caller's public key, whose
  `jwksUrl`, `http://service-keys.workerd.internal/keys/<caller>`, that
  binding alone answers. An issuer with any other `jwksUrl` is fetched as
  on every target.

In a multi-isolate bundle the module is a Worker of its own, and the props
of each isolate's binding name the one caller it signs as, so an isolate
can neither read a private key nor sign as another server. The props bound
what a caller may sign, and no callee learns who calls from them. A composed
bundle is one isolate, and its servers trust each other with everything it
holds, these keys among it.

A caller outside the bundle is verified only when its issuer needs nothing
a deploy creates. That leaves out a server on `tailscale.host` or on a
guest provider, whose key is a node of the environment's (section 6.2's
generic http edge): the build writes the bundle before any deploy, and
nothing gives it the key's public half. The bundle starts
without that issuer, the calls within it work, and an operation that
requires a caller answers that server 401 `service_unauthorized`. The build
says so for each such caller. In the other direction a `workerd.server`
calls no server on `tailscale.host`: resolution refuses the edge, since the
one joins no private network and the other has no public address.

A request from outside goes to a server by its path, and only to one the
stack exposes, wherever the bundle runs: under `stack dev`, from its
Dockerfile or on Kubernetes. Any other server is reached along its edges
alone (section 4). `entrypoint.ts` and the multi-isolate `router.ts` hold
the same routing code (`workerd_routes.go`), so an environment answers
alike in either `isolateMode`. The bundle answers `/healthz` itself, while
its process runs. For `/readyz` it asks every server it holds, exposed or
not, for that server's own, and answers 503 with the names of those that are
not ready, one that throws among them. Once these and the D1 admin hook are
answered, the first of these that applies takes the request:

1. An API the site has on its own origin (D91), at `/api/<service>`, its
   server exposed or not.
2. The exposed servers whose `routePrefix` the path is under, the longest
   prefix first. The server gets the path without the prefix, with
   `X-Forwarded-Prefix` naming it, and answers no request without it. Its
   `PublicAddress` has the prefix. Its `Address` has none, since a call
   inside the bundle does not go through the routing.
3. The site's files.
4. The exposed servers without a `routePrefix`. The bundle does not know
   their routes, so it asks each in turn and passes over one that answers
   the runtime's 404 for a path with no route. Any other answer is the
   server's own, a 404 for a row that is not there among them.
5. The site's fallback, for a `GET` no server has a route for.

Two exposed servers with the same route need a `routePrefix`: without one,
the first of them answers.

A server under a prefix (1 and 2) writes its redirects as paths of its own,
so the bundle puts the prefix back on an answer's `Location`, as `stack
dev`'s proxy and a site's Worker on Cloudflare do: `/login` from the server at
`/shelf` leaves as `/shelf/login`. A path that has the prefix stays as it is,
and so does a URL. Those proxies also translate a URL on the address they ask
the server at. The bundle asks at the browser's own host, so a URL on it is
the client's already, and it is how a server names a path outside its prefix,
such as a page of the site. A WebSocket's 101 passes as it came.

An OAuth or OpenID Connect discovery path (`/.well-known/oauth-*` and
`/.well-known/openid-configuration`, #695) is at the root, with the API's
path after the document's name, so the bundle routes it by that path:
`/.well-known/oauth-protected-resource/shelf/api/mcp` goes to the servers
under `/shelf`, and `/.well-known/oauth-authorization-server/api/ledger-api`
to the API at `/api/ledger-api` of the site's origin. The server gets the
path whole, with `X-Forwarded-Prefix` naming its prefix, as a site's Worker
on Cloudflare forwards it (`extensions/cloudflare/site.js`). With no path
after the name, the exposed servers without a `routePrefix` are asked first,
since an issuer at the root has its document at no other path, then the APIs
on the site's origin and the servers with a prefix, until one answers
anything but a 404. A discovery path that no server answers is a file of the
site's or a 404, never the site's fallback. A server the stack does not
expose is asked only as an API on the site's origin. A redirect from a
discovery path gets the prefix back like any other, since the server's other
routes are under it.

A composed bundle that reaches Postgres has a `workerd.capnp` in place of
its `wrangler.jsonc` (`workerd_composed_capnp.go`), with the same bindings
and each service's data where workerd keeps it for a `wrangler.jsonc`, so an
environment that gains its first Postgres database keeps what it stored. Two
things need it, in either `isolateMode`:

- **The connection string.** It is the value of the database's secret
  (`Database.<SERVICE>_URL`, or its setting's `urlSecret`), and `fetch.ts`
  reads it as a string while the isolate loads. That is a `fromEnvironment`
  binding of `WORKERD_SECRET_<NAME>`, which a `wrangler.jsonc` cannot write:
  its `vars` hold a value and its secrets are objects with a `get()`.
- **A private address.** A Worker's sockets, like its `fetch`, may connect
  to public addresses alone. The bundle's `bundle.ts` gives node-postgres's
  `cloudflare:sockets` import, and no other module's, a `network` service
  that admits private addresses and no link-local one. The service trusts
  the public certificate roots, and workerd checks a certificate against
  them whatever the connection's `sslmode`, so a private authority's
  certificate is refused.

node-postgres is CommonJS and requires Node's modules, so `bundle.ts`
resolves them as a server's own Workers bundle does (D92), by the one
plugin both are written with (`templates/node-modules-plugin.ts.tmpl`).

Without `kubernetes` values, resolution emits the provider's own closed
node types (`workerd:runtime/worker:Worker`, `workerd:storage/d1:Database`
and the rest), which describe the bundle. With them, it lowers to pinned
pulumi-kubernetes nodes: a Deployment, a Service, a ServiceAccount and
NetworkPolicies, and in cluster mode a headless Service and a peer
NetworkPolicy on the cluster port. One image runs the bundle, whose
`/readyz` answers for every server, so its servers, jobs, workers and site
lower to the same nodes and own them together, which `Lower` can do because
it receives the environment's other deployables
(`registry.PlatformContext.Deployables`). The Deployment reads each
deployable's secrets, a Postgres connection string among them, from their
Kubernetes Secrets. The Deployment passes the image no
command, only a cluster's options. A single-mode environment that keeps
state on disk has one replica (`workerd-single-replica`) and a
PersistentVolumeClaim, mounted where its image keeps it. The target keeps no bundles, so `stack plan` and `stack deploy`
refuse an environment with a server, job or worker on it, and its operator
builds the image and applies the nodes.

Policy rules: `workerd-cluster-opt-in` (cluster mode needs
`experimentalCluster`, an `s3://` or `gs://` bucket and the composed
bundle), `workerd-no-kv-or-cf-queues`, `public-only-if-exposed`,
`workerd-no-untrusted-sandbox` (no `SANDBOX` provider of workerd's own,
since workerd is no boundary for untrusted code), `workerd-one-site` and
`workerd-single-replica`.

Migrations run from the deploying machine: Postgres through
`superschematic-migrate` over `WORKERD_POSTGRES_URL_<SERVICE>` or
`DATABASE_URL`, and D1 through the bundle's authenticated
`POST /__superschematic/admin/d1-migrate` hook. The hook's token is a
Secrets Store binding of the composed bundle, which `workerd` reads
from `WORKERD_SECRET_WORKERD_MIGRATE_TOKEN`, and a `fromEnvironment` binding
of the multi-isolate one, from `WORKERD_MIGRATE_TOKEN`. `stack dev` runs a workerd
environment's bundle under a local `workerd` (`cli/stack_workerd_dev.go`),
against a Postgres the caller starts and migrates, and the local target's `runtime: "workerd"` runs a local environment's
TypeScript deployables in one local `workerd` process
(`internal/stack/local/workerd.go`, #1085). `tailscale.host` with
`runtime: "workerd"` ships a server's bundle to a BYO host (#1105): the
one the server's own `bundle.ts` writes, which the build writes for it as
for a server on Cloudflare Workers (section 18.5), on the workerd target
too, since a host runs one server and holds no other's values, and the
environment's bundle holds none of the host's.

The deploy writes that bundle a `workerd.capnp`
(`extensions/tailscale/host_workerd_config.go`) and not a
`wrangler.jsonc`, because of how each value reaches the Worker:

- **A literal, a parameter, a peer's address and a derived variable** is a
  `fromEnvironment` binding, a string `fetch.ts` reads as the isolate
  loads, from the variable the host's mode-0600 env file exports.
  `wrangler.jsonc`'s `vars` would put the value in the archive, and a
  derived value's secret members, which the loaders read as strings, with
  it.
- **A `Secret<T>`** is a service binding to a Worker of the bundle's own,
  `secrets.js`, whose `get()` answers a `fromEnvironment` binding.
  `secrets_store_secrets`, and workerd's own `secrets-store.js`, need
  `--experimental`.
- **An API the server calls** is a service binding to a `network` service,
  since a Worker's `fetch` may not connect to a private address. The
  `network.http` connector derives no binding, so the config writes the
  field's `_BINDING_NAME` and `_BINDING_WORKER`. A server with a peer's
  address may `fetch` the tailnet's addresses beside public ones.
