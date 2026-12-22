---
title: TypeScript
description: Install the CLI, write a schema, build it, and consume generated TypeScript types and the TypeScript SDK.
sidebar:
  order: 2
---

You author schemas in TypeScript (or JSON/YAML). Generated TypeScript types
and the TypeScript SDK are npm packages whose names come from `npm_scope`
in [superschematic.toml](/superschematic/reference/naming/).

## Requirements

- Node 22.12 or newer (CI uses the `NODE_VERSION` pin in `tools.env`).
- Bun, which installs the generated workspace and runs a TypeScript
  server (CI and a server's image use `BUN_VERSION` in `tools.env`).
- The [CLI](/superschematic/install/go/), built from this repository until
  the first tag.

The TypeScript frontend needs the authoring packages on the module path.
Until they are published, resolve them from the checkout (`packages/` and
the superscalar TypeScript binding). `examples/acme-schematic/schemas` shows
the `tsconfig` paths.

## A TypeScript project without Rust

A project whose servers, jobs and sites are all TypeScript needs Go, Bun,
Node and Docker, and no Rust (D82). The Rust build products a checkout
takes, superscalar's static archive and TypeScript binding, the
version-graph core, and the behaviors' core wasm32 module, come prebuilt for
linux and darwin on x64 and arm64, built from the commits the checkout pins
by its prebuilt-deps workflow:

```
git clone https://github.com/parable-work/superschematic && cd superschematic
scripts/superscalar-dep.sh --prebuilt
make cli
(cd runtime/http/typescript && bun install && bun run build)
```

1. `scripts/superscalar-dep.sh --prebuilt` downloads superscalar's Go
   binding with its static archive, and its TypeScript binding with the
   napi addon for your platform and the browser and workerd builds over
   its WebAssembly core. It checks the manifest against the digest
   `prebuilt.pin` pins and each file against the manifest, refuses any
   that differs, and stages them under `third_party/superscalar` as a
   build from source leaves them. With no `cargo` on `PATH`, the script
   does this unasked, and so does `make cli`.
2. `make cli` builds `bin/superschematic`, which links superscalar's
   archive alone, and the migration runner, `bin/superschematic-migrate`,
   which needs no cgo. Put `bin/` on `PATH`, or name the runner with
   `SUPERSCHEMATIC_MIGRATE`, for `stack dev`.
3. The HTTP runtime, `@superschematic/http-runtime`, is TypeScript: its
   build links the superscalar binding the first step staged.

Then `superschematic init --superschematic <checkout>` (or
`superschematic init --template api-auth --language typescript --superschematic <checkout>`
for a wired starter) writes a schemas
root whose naming file points at the checkout, and `superschematic stack
dev` runs the project: Postgres in Docker, each TypeScript server on Bun,
and each site's build, or its dev server
([static sites](/superschematic/guides/static-sites/#with-a-dev-server)).

A schema with a [version graph](/superschematic/reference/version-graphs/)
takes the version-graph core too: `bun run build` in
`runtime/versiongraph/typescript` stages its prebuilt wasm32 module when
`cargo` is missing, and `scripts/versiongraph-archive.sh --prebuilt`
stages its static archive for a Go binary. A schema whose tables compose
behaviors takes `@superschematic/rules` too: `bun run build` in
`runtime/rules/typescript` stages its prebuilt wasm32 module when `cargo` is
missing, and a generated server's Dockerfile downloads that module from the
prerelease `prebuilt.pin` pins, checked against the pinned digest, rather
than build it with Rust, when the pin's `rules` key is the checkout's (with
no such pin it builds the module from the checkout). An API's
[app](/superschematic/guides/stacks/#apps) is the project's own Rust program,
which `stack dev` builds with cargo, so a project with one needs Rust too:
no prebuilt stands in for the project's code.

`SUPERSCHEMATIC_PREBUILT_URL` points the scripts at another copy of the
prebuilt releases, a URL or a directory holding `<tag>/<file>`
(`scripts/prebuilt_deps.py` says how they are laid out).

## Install

From `v0.1.0-alpha.1`:

```
npm install @superschematic/schema @superschematic/schema-config
npm install @superschematic/db      # DB schemas
npm install @superschematic/api     # API schemas
npm install @superschematic/stack   # Stack schemas
```

Pre-releases publish under the `next` dist-tag
(`npm install @superschematic/schema@next`). The CLI install is on the
[Go](/superschematic/install/go/) page.

## Write a schema

`schemas/services/catalog/schema.config.ts`:

```ts
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "catalog",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
```

`schemas/services/catalog/src/catalog.schema.ts`:

```ts
export abstract class Money {
  amountCents: number;
  currency: string;
}
```

A DB schema imports table helpers from `@superschematic/db`. An API schema
imports `@rest`, `Authenticated` and friends from `@superschematic/api`.
Decorators and type wrappers must resolve from an
[authoring package](/superschematic/reference/naming/);
any other import is a load error.

## Build

```
superschematic build schemas/services/catalog
```

TypeScript types land under `schemas/dist/types/typescript/catalog` as
`@schemas/catalog-types` (the default `npm_scope` is `@schemas`). Until you
publish the generated package, consume it from a Bun workspace that
contains it: the output root's workspace below, of which an
implementation at the
[`typescript` implementation path](/superschematic/reference/naming/#implementation_pathstypescript)
is a member. A `file:` specifier from an app outside a workspace does not
install a types package that has a `file:` or `workspace:` dependency of
its own.

`schemas/dist/package.json` is a private Bun workspace root
(`@schemas/workspace`) whose workspaces are every generated TypeScript
package (`types/typescript/*`, `sdk/typescript/*`, `api/*` and the
stacks' servers, `server/*/*`) and the TypeScript implementations, at the
naming file's `[implementation_paths]` `typescript` template under the
parent of the schemas root. A package of your own in another directory,
a one-off job or a tool, joins the workspace when the naming file lists
its directory in
[`implementation_paths.typescript_packages`](/superschematic/reference/naming/#implementation_pathstypescript_packages),
and then depends on a generated package with `workspace:*`, which the
install links. A types package whose schema declares a
[version graph](/superschematic/reference/version-graphs/) depends on
`@superschematic/versiongraph`, with a `file:` path when
[`paths.versiongraph_typescript`](/superschematic/reference/naming/#pathsversiongraph_typescript)
is set and `*` otherwise. A types package depends on the scalar library
(`superscalar`) the same way, through
[`paths.scalar_typescript`](/superschematic/reference/naming/#pathsscalar_typescript),
and on another schema's types package with `workspace:*`. The root
depends on `superscalar` too, and where `[paths]` names a checkout of
`superscalar`, the version-graph runtime or the
[HTTP runtime](/superschematic/reference/naming/#pathshttp_runtime_typescript),
its `overrides` point every dependency on that package at the checkout
with a `file:` path from the root.

`@superschematic/versiongraph` is unpublished until the first tag, and
`superscalar` until superscalar's first release. Until then the registry
holds each name at version 0.0.0, with no code: a `*` dependency installs
it, and the package that imports it fails when it runs. So set both paths
to a checkout; `superschematic init` writes them. The version-graph
package loads from its `dist/`: build it in
the checkout first (`bun install && bun run build` in
`runtime/versiongraph/typescript`, which builds the core with cargo and
its `wasm32-unknown-unknown` target, or without cargo stages the prebuilt
module, as [above](#a-typescript-project-without-rust)). Its engine runs as `Engine`, whose
operations return promises, or `SyncEngine`, over a driver that blocks,
and keeps a graph in Postgres (`pg`) or SQLite (`node:sqlite` or
`bun:sqlite`); see
[The engine and its adapters](/superschematic/reference/version-graphs/#the-engine-and-its-adapters).

Run `bun install` in `schemas/dist` or in any generated package under
it, and again after each build. Every install writes the one `bun.lock`
at the root, and links each implementation's dependencies into its own
`node_modules`. An install inside an implementation does not find the
root, which sits in the output root, not above it, so add a dependency
to an implementation's `package.json` and install in `schemas/dist`.
Install with Bun: npm rejects the `workspace:` protocol.

The implementations, and the sites, are members of `schemas/dist`'s
workspace alone, the default output root's. An output root you build into
with `--out` lists, in their place, `impl/*`: the copies its stack's
build makes of the implementations its TypeScript servers, jobs and
workers build against, each under its package's name, with each
dependency on a path (`file:`, `link:`, `./`, `../`) re-based for the
copy's directory. So `bun install` there links the copies, and leaves
each implementation's `node_modules` linked to `schemas/dist`; edit the
implementation, not the copy, which the next build into that root brings
up to date. The copy leaves out `node_modules`, `.git`, a `bun.lock`
beside the package's `package.json`, and what the package's `.gitignore`
files leave out.

Commit `schemas/dist/bun.lock`, so every install of one commit takes the
same versions: a TypeScript server's image and the generated CI install
frozen to it. No build removes it, and the root `package.json` it pairs
with is the same on every build of the same schemas, so the lockfile is
the one file of `schemas/dist` to commit. Write it after building every
service (`build-all`), so it names every package. An output root that
holds only some services' packages, as a stack's build leaves it, leaves
out of the workspace each implementation or site that depends on a
package it lacks, and `stack dev` installs it with `--no-save`, which
keeps the lockfile as it is. Git cannot take back a
file under an ignored directory, so ignore the output root's contents
rather than the directory:

```gitignore
schemas/dist/*
!schemas/dist/bun.lock
```

Where a broader rule such as `dist/` ignores the directory, add `!/dist/`,
`/dist/*` and `!/dist/bun.lock` to `schemas/.gitignore`. The build of a
stack with a TypeScript server names the rule that hides the lockfile in
one line, and never edits your ignore files.

## Consume generated types

```ts
import { parseMoneyJson, type Money } from "@schemas/catalog-types";

const money: Money = parseMoneyJson(`{"amountCents":199,"currency":"USD"}`);
// throws when the payload is rejected

import { parseMoneyJsonNonStrict } from "@schemas/catalog-types";
const loose = parseMoneyJsonNonStrict(payload);
```

Every object type gets `parse<Type>Json`, `parse<Type>JsonNonStrict`,
`parse<Type>Yaml` and `parse<Type>YamlNonStrict`. Each fills the
`Default<T, V>` values the payload leaves out, in the document and in
every object nested in it: a nested object, a list item, a map value and
the member a union value is. `apply<Type>Defaults`, and
`apply<Union>Defaults` for a union, return a copy of a value filled the
same way and validate nothing. Each parser then runs
`validate<Type>`, which rejects a field value of the wrong JSON type, such
as `"5"` in a `number` field, with `type` at the field's path. A
`Generic.JSON` field takes any JSON value but null: a null or missing
required one is `required`. An optional one also takes null, and the
parsers keep it apart from an absent one, as `null` and `undefined`
([null in an optional Generic.JSON](/superschematic/reference/json-scalars/#null-in-an-optional-genericjson)). A `Generic.StringMap` field takes a JSON
object and an `Embedding.Vector` field a JSON array, or the value's JSON
text; any other JSON type is `type`
([JSON-valued scalars](/superschematic/reference/json-scalars/)). Type-only imports (no runtime) come from
`@schemas/catalog-types/types`.

Every object type and every union also gets `parse<Name>FromJSON`, which
reads a value as it arrives on the wire into its runtime types: a
date-time field becomes a `Date`, a nested object or union field runs its
own parser, and a `@strictJSON` type runs `parse<Type>Json`'s checks. A
union's parser picks the member every language picks, by one structural
predicate the generator writes for Go, TypeScript, Rust and Python alike.
When every member marks the same field `@internalMetadata`, that field's
value names the only candidate. Otherwise the candidates are the members
whose fields include every payload key and whose tags the payload does
not contradict, a tag being a field that two or more members declare with
distinct string or enum defaults; when none of them reads the payload,
the members whose tags the payload allows. The first candidate that reads
the payload is the member. A member reads it when the payload is an object, a `@strictJSON` member's holds no key the
member does not declare, each required field without a default is present
and not null, and each field present has its JSON kind at every list level
and in every map value, none of them null: an enum's value is one of its
values, a scalar's passes the scalar's validator (a UUID, a date, a
date-time), a nested object is one its type reads and an inner union one
some member reads. A field's own rules (a `min`, a `pattern`) take no part: a member
that breaks one is picked, and its parser refuses it with `validation
failed`. A value that is not an object, or that no member reads (an
unknown discriminator included), throws `ParseError` with `does not match
the declared type`, the reason the Go and Rust decoders give, and a
message that says which; `null` and `undefined` are returned as they
are.

A union also gets `validate<Union>`, which validates the member its parser
picks by the member's own validator, with the member's defaults filled in,
so the errors sit at the member's paths (`number`, not `card.number`). A
value no member reads, or that is not an object, validates: it is the
parser's to refuse, as the Go and Rust decoders refuse it before any
validator runs. A type's `validate<Type>` validates each union field with
it, the member's errors nested under the field's path at each list level
and key (`payment.number`, `shapes[1].radius`, `byName.a.radius`), as the
Go types' `Validate` reports them.

Two keys of the naming file change this.
[`typescript.tagged_union_decode`](/superschematic/reference/naming/#typescripttagged_union_decode)
`= "tag"` makes a discriminated union's functions read the member the
discriminator names with the member's `parse<Member>FromJSON`, as the
member reads on its own, and `validate<Union>` reports that member's
errors.
[`typescript.unknown_union_member`](/superschematic/reference/naming/#typescriptunknown_union_member)
`= "pass_through"` makes `parse<Union>FromJSON` return a value no member
reads as it is, where `validate<Union>` and the validating parsers refuse
it.

The naming file's
[`[typescript]`](/superschematic/reference/naming/#typescript) table
changes some of these shapes, for TypeScript code that another compiler's
output shaped: a constant of each type's declared limits and of each
operation's argument limits (`limit_constants`), a module of its own for
each union's parser and validators, `validators/types/<union>.ts`
(`union_validator_modules`), a constant of the `title:` and `action:`
lines of an enum's members' comments (`enum_text_constants`), and an
SDK's `./permissions` entry, the permissions each operation's route
requires (`sdk_operation_permissions`), and SDK methods that answer with the
payload object their response interceptor saw, decoded in place
(`sdk_decode_in_place`). Its `hono_version` names the Hono release
the generated API package and server depend on, for a workspace that pins
another than the core's, and its `yaml_package` names the package
`parse<Type>Yaml` reads YAML with, `js-yaml` or `yaml`. Every key defaults
to the output this page describes.

## Load environment variables

A schema with an `@envVars` class gets its loader in the types package,
under the `./config` export:

```ts
import { loadShopConfig } from "@schemas/shop-config-types/config";

const config = loadShopConfig();   // reads process.env; pass a map in tests
config.PORT;                       // a number; the schema default when unset
config.API_KEY.reveal();           // a Secret<string> field is a SecretValue
JSON.stringify(config);            // ... "API_KEY":"[secret]" ...
```

`load<Type>` parses each variable by its schema type: a `number` is an
integer, a boolean is `true` or `false`, an enum is one of its values, and
a scalar runs its validators. An unset or empty variable takes the schema
default, else `null`. The loader throws `EnvConfigError` naming every
missing or invalid variable, never its value. A `Secret<T>` field prints
as `[secret]` everywhere except `reveal()`. The loader reads no `.env`
file ([D22](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d22-a-typescript-env-loader-in-the-typescript-types-package)).

## Consume a generated SDK

An API schema with `outputs.sdk` for TypeScript writes
`@schemas/<name>-sdk`. It needs `outputs.types` for TypeScript too: the SDK
decodes responses and validates inputs with the types package, a peer
dependency, and the build refuses the config without it. The class is
`<Name>SDK`:

```ts
import { CatalogSDK } from "@schemas/catalog-sdk";

const sdk = new CatalogSDK({
  baseUrl: "https://api.example.com",
  auth: { token: process.env.API_TOKEN },
});

const product = await sdk.product.getProduct(id);
```

`auth.token` is a static token. `auth.getToken` is called per request.
`setToken` / `clearToken` change the token after construction. The SDK of
an API with an operation that needs a caller (`@auth`,
`@requirePermission`, `@requireOwnership`) sends the token on every request
as `Authorization: Bearer <token>`. Each namespace is a camelCase field,
and operation sets that share a namespace share it: `ProductQueries` and
`ProductMutations` are both `sdk.product`.

A union argument, alone, in a list or in a map, is validated before the
request by the types package's `validate<Union>`: a null element or value
is `required` at its path, and each value's member breaks its own rules at
the value's path, nested (`shape.radius`, `shapes[1].radius`), as the route
reports them. A value no member reads is sent as it is, and the route
refuses it. A union field of an input is validated by the input's
`validate<Type>`, in the same way. Either way the value is sent as JSON,
a `Date` field as its RFC 3339 text, as an input is.

A response is read as its type, at each list level, in each value of a
map and in each item of a page. An object type or a union goes through the
types package's `parse<Name>FromJSON`, so a date-time field is a `Date`, a
union is the member its parser picks, and a `@strictJSON` type is checked.
That holds for a type the schema imports from another schema as for one it
declares: the types package re-exports the other package's parser, so an
API that answers with a database schema's table reads it the same way. It
holds for every method alike: a single read, a read that may be null, a
list, a page, a map, a subscription's results and a behavior operation's
result. A value its parser refuses rejects the call with the types
package's `ParseError`. An enum or a scalar stays the value the API sent,
and an `@httpBinaryStream` body is returned unread.

`serviceCredential: { token, headers }` is the calling service's own
credential
([D37](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d37-a-service-caller-beside-the-end-user-admitted-per-operation)):
`token(fresh)` returns it, and the SDK sends `Bearer <token>` in
`Service-Authorization`, or in each of `headers`, on every request. A 401
whose code is `service_unauthorized` calls `token(true)` once and retries,
without the end-user refresh. A server forwards its own caller per call
with `{ forward: ctx }` as a method's last argument: the call sends
`ctx.bearerToken` as `Authorization`, or none when it is null, instead of
the configured token, and does not refresh it.

`client: { name, version }` names the app the SDK runs in, which it sends
as `X-Client-Version`
([The client's name and version](/superschematic/guides/client-sdks/#the-clients-name-and-version)).
A method of an `@idempotent` operation sends an `Idempotency-Key`, the
call's `idempotencyKey` or a fresh UUID
([An idempotency key](/superschematic/guides/client-sdks/#an-idempotency-key)).
A call that names `ifMatch`, the `_version` a view of an `@optimistic` or
a `@versioned` table carried, sends it as `If-Match`, so the write is
refused with a 409 when the row has moved on since it was read
([The version a write expects](/superschematic/guides/client-sdks/#the-version-a-write-expects)).

An operation without an input type takes its arguments in order after the
path parameters, then its query parameters as one object, if it has any,
and an `AbortSignal` or `RequestOptions` (`{ signal, forward,
idempotencyKey, ifMatch }`). A plain
object in the first argument's place is instead all of its arguments by
name, followed by the query parameters and the signal or options. They
travel where the route reads them: on `GET` in the query string, and on
every other method, `DELETE` included, as the fields of the JSON body.

A map argument (`Record<string, T>`, `Record<string, T[]>` for a map of
lists) is sent as that JSON object. Since a plain object in first place is
the arguments by name, a map that comes first is passed that way:
`sdk.tag.nameShades(id, { shadeByName: { a: "light" } })`. Before the
request, an absent required map is `required` and a value that is not an
object is `type` at the argument. A null value or list element is
`required` at `name[key]` or `name[key][i]`, a list value that is not an
array is `type` at `name[key]`, and each value or element runs the types
package's validator for `T` there, an object type's fields at
`name[key].field`. Every failure is thrown at once in one
`ValidationError`.

A method resolves to the response's type: `T[]` for a list,
`Record<string, T>` for a map (`Record<string, T[]>` for a map of lists),
and `T | null` for a `Nullable<T>`, which resolves to `null` when the
server answers null. An object type's or a union's values in a map are
decoded one by one, as a list's elements are.

A `@subscribable` operation also has `subscribe<Operation>`, an async
iterator of its results, and the package exports a live client beside
the SDK, `./store`, `./live` and `./react`: one shared stream per
operation and arguments, all of them over one socket when the API sets
`multiplexWebSocket`, a `@paginated` one read a page at a time, writes
that may show before the server answers, and a React hook per operation
and per write (#698;
[The TypeScript live client and React hooks](/superschematic/guides/subscriptions/#the-typescript-live-client-and-react-hooks)).

## Serve a generated API

An API schema can be served by a generated TypeScript router instead of the
Go server. Set the server language in `schema.config.ts`:

```ts
outputs: {
  types: { [TargetLanguage.TypeScript]: { enabled: true } },
  api: { enabled: true, language: "TYPESCRIPT" }
}
```

The server needs `outputs.types` for TypeScript, as above: the router
validates requests with the types package's decoders, a peer dependency,
and the build refuses the config without it. Each API it `calls` needs
`outputs.sdk` for TypeScript, for the client its `Deps` holds.

The build writes `schemas/dist/api/<name>` as `@schemas/<name>-api`:
`interfaces.ts` has one `<Namespace>Implementation` interface per operation
namespace, and `router.ts` has `buildRouter(implementations, options)`, which
returns a Hono app. The router decodes path and query parameters, parses
JSON bodies with the generated `parse<Input>Json` decoder, applies
`@publicRoute`, `@auth` and `@requirePermission`, `@bodyLimit`,
`@rateLimit` and `@timeout`, and writes the `{data, meta: {requestId}}` and
RFC 9457 problem envelopes. It serves the OpenAPI document at
`GET /api/openapi.json`, with its page at `GET /api/docs`, as the Go and
Rust servers do
([OpenAPI](/superschematic/guides/api-routes/#openapi)), and, with
`outputs.api.mcp: true`, the API's visible `@mcp` tools at
`POST /api/mcp`
([An API's MCP endpoint](/superschematic/reference/mcp-tools/#an-apis-mcp-endpoint)).
It is built on `@superschematic/http-runtime`
(the `http_runtime_npm_package` naming key) and Hono, which are its peer
dependencies.

The package also says what the implementation is built from, as the Go
server's does
([Start an implementation](/superschematic/guides/api-routes/#start-an-implementation)).
`deps.ts` declares `Deps`, which holds the API's `config` when it has
one, a `pg` Pool `db` for its database (its `authDb`, or its one DB
dependency), or a `SqlDatabase`, D1's interface, for one that lists sqlite
first, and `orm`, the database's generated repositories on that dialect,
when the database has tables and TypeScript types
([Database tables](/superschematic/guides/database-tables/#typescript)):
`createOrm` over the pool, and `createOrm` of its `./orm/sqlite` entry over
a SQLite file, and on Cloudflare Workers over a D1 binding
([On SQLite and D1](/superschematic/guides/database-tables/#on-sqlite-and-d1)),
a TypeScript SDK client of each API it `calls` (`shopApi`
for `shop-api`), a `Bucket` for each bucket it lists (a `ContentBucket`
for one that names its objects by their content), a `MemoryStore` for
each memory store it lists, and a `logger`, the HTTP runtime's JSON-lines
logger. Over a database whose DB service lists `sqlite` first, `db` is a `SqlDatabase`, D1's interface,
which a D1 binding gives a Worker and a SQLite file gives `stack dev`.
`Constructor`, `(deps: Deps) => Implementations | Promise<Implementations>`,
is the type of the implementation's `create`, and an API with a route
that needs an end user also declares `AuthenticatorFactory`, the type of
its `authenticate`, which builds the `Authenticator` from `Deps`. An API
with a `@manualRouteRegistration` operation declares `ManualRoutes`, a
`ManualRouteHandler` per such operation, and `ManualRoutesConstructor`,
the type of the implementation's `createManualRoutes`, which builds the
handlers from `Deps`. An API with
[jobs](/superschematic/guides/stacks/#jobs) declares `Jobs`, a method per
job, `shipOrders(signal: AbortSignal): Promise<void>`, and
`JobsConstructor`, the type of the implementation's `createJobs`; one with
[workers](/superschematic/guides/queues/) declares `Workers`, a method
per worker that handles one message of its queue,
`fulfilOrders(message: OrderPlaced, signal: AbortSignal): Promise<void>`,
and `WorkersConstructor`, the type of its `createWorkers`.
`config.ts` declares `EnvConfig` and `loadEnvConfig()`, which reads the
`@envVars` settings through the types package's loader, and the fields a
[stack](/superschematic/guides/stacks/) derives for the API's edges through
the HTTP runtime's `loadDatabase`, `loadService` and `loadCallers`: a
`Database` per database, a `Service` per `calls` entry and, for an API
with `@requireService` or `@allowService`, its callers field
(`SHOP_API_CALLERS`), what its `serviceAuthenticator` checks, whose
variables `values-schema.json` lists for a deployment outside a stack. It
throws a `StackConfigError` that names every variable missing or
invalid.

The implementation is a package of its own at the naming file's
[`[implementation_paths]`](/superschematic/reference/naming/#implementation_pathstypescript)
`typescript` template, `typescript/<service>` from the parent of the
schemas root by default. A stack's build writes a missing one for each
API its servers serve, and so do `build --scaffold` and
`build-all --scaffold` for each TypeScript API built: `package.json`
(`@schemas/<service>-implementation`), `tsconfig.json`, and an `index.ts`
whose `create` is a `Constructor` and whose methods throw the runtime's
`notImplemented()`, which answers 501, with an `authenticate` that
establishes no end user, a verifier for each `@hmacVerified` provider
that refuses every request, and a `createManualRoutes`, a `createJobs`
and a `createWorkers` whose handlers and methods throw it too. It never
writes into a directory that holds a `.ts` file, so an implementation
that predates its manual routes, jobs or workers fails the stack's build,
which says what to add.

The scaffold's `package.json` depends on the API's package and types
package, the database's types package when the API has a worker, a
deriver or the ORM in its `Deps`, the definitions of each memory store it
lists, and the runtime. When the API gains one of these after the
scaffold, as a worker that names its database's queue, the stack's build
warns, naming the line to add, and leaves the file as it is:

```
warning: stack shop-stack: the implementation of shop-api, at typescript/shop-api, does not depend on @acme/shop-db-types, which its scaffold depends on now; the build wrote the package's package.json once and does not write it again, so add

    "@acme/shop-db-types": "workspace:*"

to its dependencies (D100)
```

To make a branded scalar value, import its constructor from the types
package the implementation already depends on, which re-exports
superscalar's `parse<Scalar>Strict` and `normalize<Scalar>Strict` for each
scalar its schema uses
([branded values](/superschematic/guides/modeling-types/#branded-values-in-typescript)).

In a [stack](/superschematic/guides/stacks/), the build writes each
TypeScript server's entrypoint at `schemas/dist/server/<stack>/<server>`:
a `package.json` in the output root's Bun workspace, which depends on the
API packages, the implementations by their `package.json` names and the
SDKs of the APIs called, a `main.ts` that builds each implementation from
its `Deps` with `create(deps)` and `authenticate(deps)`, and the handlers
of its manual routes with `createManualRoutes(deps)`, which it hands the
router as `manualRoutes`, mounts each router on one Hono app and serves
it with `Bun.serve` beside `/healthz` and `/readyz`, and a Dockerfile. The
server closes a connection that was idle for 10 seconds, as Bun does by
default, and states that time in the `Keep-Alive` header of each response
([Idle connections](/superschematic/guides/client-sdks/#idle-connections)). A
server that serves an API with `@requireService` or `@allowService` and
calls it from another API it serves awaits `loopbackServiceAuth(...)` at
start, a key only its process holds: its client of that API sends the
key's token to the server's own loopback URL, and the API's
`serviceAuthenticator` takes the callers field with the key accepted
(`loopback.accept(config.callers)`), which admits the server itself
([Service callers](/superschematic/guides/auth-and-permissions/#service-callers)).
`superschematic stack dev` runs it with `bun main.ts` after one `bun
install` in `schemas/dist`, or, with `--out`, in that output root, whose
servers build against its copies of the implementations. Each job and worker of the API gets a package
of its own beside it, whose `main.ts` builds the same `Deps` and runs the
job once, or the worker's claim loop.
Neither serves a request, so a stack gives neither the callers field. For
an API with one, `config.ts` adds `loadBackgroundEnvConfig()`, which the
job's and the worker's `main.ts` call: it loads what `loadEnvConfig()`
does, but leaves the callers field without issuers.

An operation without an input type reads its other arguments from the JSON
body object (on `GET`, from the query string). Each body argument is the
JSON value it holds, alone, as a list (`T[]`) or as a list of lists
(`T[][]`):

- A string, enum, UUID or timestamp argument takes a JSON string, a
  number or integer argument a JSON number, and a boolean argument a JSON
  boolean. Any other JSON type answers 400 with `type`: `"5"` is not a
  number, and `5` is not a string.
- A `Generic.JSON` argument takes any JSON value but null, and the
  implementation receives that value. An optional one also takes null:
  the implementation receives `null`, apart from an absent one, which is
  `undefined`.
- A `Generic.StringMap` argument takes a JSON object and an
  `Embedding.Vector` argument a JSON array, as the generated types send
  them; any other JSON type, the value's JSON text included, answers 400
  with `type`. See [JSON-valued scalars](/superschematic/reference/json-scalars/).
- An argument of an object type goes through that type's generated
  `parse<T>Json` decoder, so the implementation receives objects. An
  element the decoder refuses answers "does not match the declared type".
- A list is its JSON array. A comma inside an element stays there, and an
  empty string is an element. Only a list in the query string is read from
  repeated keys and comma-separated values.
- A map (`Record<string, T>`) is a JSON object, and the implementation
  receives a `Record<string, T>`. Each value follows the element rules at
  `name[key]`; a map of lists (`Record<string, T[]>`) has each list at
  `name[key]` and its elements at `name[key][i]`. `{}` satisfies a
  required map, and list bounds do not bound a map. A map travels only in
  the body.

A list follows the
[list rules](/superschematic/reference/arrays-of-arrays/#list-rules):
`[]` satisfies a required list, `listMin` and `listMax` bound the list,
and each element is checked at `name[i]`. A null element answers 400 with
`required`, and an element of the wrong JSON type with `type`. A list in
the query string, a `GET` argument or a `QueryParam<T[]>`, is read as the
Go routes read it: each item is its JSON value (a number is a JSON number,
so `0x10` is not one, and a boolean is a spelling Go's `strconv.ParseBool`
accepts) and is checked at `name[i]`. A scalar-typed argument, in the
path, the query or the body, is checked against the scalar's own length,
pattern and range, and a value that fails
answers with the rule it breaks (`pattern`, `minLength`, `maxLength`,
`min`, `max`). The problem `details` carry the `path` and the rule in
`errors`. A union field of the input or of an object argument is
validated as its member by the input's `validate<Type>`, so a member that
breaks its own rules answers 400 with `validation failed` and the member's
errors under the field's path (`payment.number`), and is then read with
the union's `parse<Union>FromJSON`, so the implementation receives its
member with date-time fields as `Date`. A union value no member reads
answers 400 with `does not match the declared type`, as the Go and Rust
servers answer it. A body argument whose type is a union, alone, in a list
or in a map, is an object argument: `parse<Union>Json` checks the member
the union picks by its rules and `parse<Union>FromJSON` reads it, and a
value that is not an object, that no member reads or whose member breaks a
rule is refused as an object argument is, `does not match the declared
type` at the argument.

```ts
import { Hono } from "hono";
import { errorHandler, notFoundHandler } from "@superschematic/http-runtime/hono";
import { buildRouter, type Implementations } from "@schemas/catalog-api";

// ProductQueries and ProductMutations share the `product` namespace.
const implementations: Implementations = {
  product: {
    getProduct: async ({ id }, ctx) => loadProduct(id),
  },
};

const app = new Hono();
app.route("/", buildRouter(implementations, {
  authenticate: async ctx => callerFor(ctx.bearerToken),
}));
app.notFound(notFoundHandler());
app.onError(errorHandler());
```

The router decides nothing about who the caller is. `authenticate` returns a
principal (`{ subject, permissions }`) or null. A route that needs a caller
answers 401 without one, and 403 when the caller's permissions cover none
of the route's. A granted permission covers itself and every permission
nested under it (`carts` covers `carts.write`). Pass `permissionMatcher` to
use another rule. An operation declared `@manualRouteRegistration` is gated
the same way and then handed to `options.manualRoutes.<operation>` with the
Hono context, for a streaming response or anything else the JSON router
cannot express. A stack's server passes the handlers the implementation's
`createManualRoutes` builds. The config needs neither `public` nor
`authDb` for this server: those wire the Go server's auth middleware to
an auth store.
`ctx.bearerToken` holds the token of a `Bearer` `Authorization` header;
any other scheme, such as an API key, reaches `authenticate` untouched in
`ctx.headers`. With `auth_provider = "oidc"`, the API package exports
helpers that build an `authenticate` over tokens an OpenID Connect issuer
signs, and its sign-in routes; with `users = "login"` or `"directory"` the identity service
takes those tokens, and there is no `authenticate` to write
([OpenID Connect sign-in](/superschematic/guides/oidc/)).

`authenticateService`, beside `authenticate`, establishes a calling
service from its `Service-Authorization` credential
([Service callers](/superschematic/guides/auth-and-permissions/#service-callers)).
`serviceAuthenticator(config)` from `@superschematic/http-runtime` is the
standard one. With it, every route verifies a credential that is present
and puts the caller on `ctx.serviceCaller`, and a route with an
`@requireService` or `@allowService` clause admits by it, after the body
limit and before `authenticate`. Without it, such a route answers 401
`service_unauthorized`.

An encrypted operation must be `@manualRouteRegistration`, and the build
fails with the operation named when one is not: one in an `Encrypted`
operation set, one declared `@encrypted`, or one whose result or an
argument is an `EncryptedField<T>`
([Encrypted payloads](/superschematic/guides/api-routes/#encrypted-payloads)).
The Go server decrypts such a body with its `PayloadDecryptor` before it
parses it. The TypeScript router has no decryption step and would hand the
ciphertext to the body parser, so the service's handler decrypts the
payload and decodes it.

An operation that uploads files is an ordinary route
([Files](/superschematic/guides/api-routes/#files)): the router reads its
`multipart/form-data` body, checks each file against its field and hands
the method the files in `args.files`, beside `args.input` without the file
fields. Its body cap is `@bodyLimit`, or without one the files' limits
beside `bodyLimitBytes`. An operation whose result is a `FileDownload`
returns `{ body, filename }`, and the router answers the file with its
`Content-Type` and `Content-Disposition`, or 304 to a request that holds
the `etag` or the `lastModified` it returns beside them
([A file a page shows](/superschematic/guides/api-routes/#a-file-a-page-shows)).

The router's options by operation, `bodyLimits`, `rateLimits`,
`timeouts` and `manualRoutes`, are keyed by the operation's name, or by
its namespace and name (`orderStatusTransition`,
`shipmentStatusTransition`) for an operation whose name another namespace
shares. An API that serves a table's behavior operations
([A table's behavior operations](/superschematic/guides/api-routes/#a-tables-behavior-operations))
takes its database's repositories as `orm`, `createOrm(pool)` from the
database's types package (`<package>/orm`), and `buildRouter` throws
without them; `Implementations` has no method for those operations, and
the router runs each through the repositories with the caller
`authenticate` returned. An API with a `@tableOperation` takes `orm` the
same way, and has no method for an operation so marked
([Operations the build serves](/superschematic/guides/api-routes/#operations-the-build-serves)).

An `@hmacVerified` operation
([Webhooks](/superschematic/guides/api-routes/#webhooks)) runs its
provider's verifier before every other step, a manual one's included.
`Implementations` has a `webhookVerifiers` property for each provider, so
tsc fails without one, and `buildRouter` throws. A verifier is Hono
middleware: it throws an `HttpProblem` for a signature that does not
match, and awaits `next()` for one that does. It may read the body; the
route reads a copy taken before the verifier ran.

```ts
import { createHmac, timingSafeEqual } from "node:crypto";
import { HttpProblem } from "@superschematic/http-runtime";
import type { WebhookVerifier } from "@superschematic/http-runtime/hono";

const verifyGitHub: WebhookVerifier = async (c, next) => {
  const expected = Buffer.from("sha256=" + createHmac("sha256", secret).update(await c.req.text()).digest("hex"));
  const sent = Buffer.from(c.req.header("x-hub-signature-256") ?? "");
  if (sent.length !== expected.length || !timingSafeEqual(sent, expected)) {
    throw new HttpProblem(401, "The webhook signature does not match", { code: "invalid_signature" });
  }
  await next();
};

const implementations: Implementations = {
  // ...one object per operation namespace
  webhookVerifiers: { github: verifyGitHub },
};
```

For a provider that signs with a JWT carrying the body's SHA-256, such as
Plaid, `jwtBodyHashVerifier` from the same module is the verifier
([A JWT that carries the body's hash](/superschematic/guides/api-routes/#a-jwt-that-carries-the-bodys-hash)).
It verifies with WebCrypto, so it runs on Node.js, Bun and Workers.

The platform features of D152 to D159 are built in TypeScript first, with
their Go and Rust parts mostly left:
[runtime providers](/superschematic/guides/runtime-providers/),
[references and files on any row](/superschematic/guides/database-tables/#references-and-files-on-any-row),
[recurrence and the calendar](/superschematic/guides/database-tables/#a-rows-recurrence-and-the-calendar),
[search across tables](/superschematic/guides/database-tables/#search-across-tables),
[events and notifications](/superschematic/guides/notifications/),
[outside parties](/superschematic/guides/parties/) and
[agent runs](/superschematic/guides/agent-runs/). Several need the app to
wire their routes or their runtime into its server; each guide says how,
and what is left.

[Development mode](/superschematic/guides/development-mode/#from-typescript)
runs a project's tables in the Rust handler built for WebAssembly, which
`@superschematic/rules-handler` mounts in a TypeScript server you write.

The generated package ships TypeScript sources, so run it with Bun, a
bundler or a TypeScript loader. The runtime ships compiled JavaScript with
declarations. `examples/acme-schematic`
(`shop-storefront` and its `storefront/` app) is a complete example.

### A schema and a caller for each request

`buildRouter(implementations, options)` serves one database schema with
one set of implementations, as whoever its `authenticate` establishes. A
host that serves many Postgres schemas of one database from one process,
behind a pooler in transaction mode and a gateway that has already
resolved the caller, binds each request instead.

**The repositories, to a schema.** `createOrm(pool, { schema })` opens the
generated repositories bound to one schema. Every statement they run is in
a transaction whose first statement is
`SET LOCAL search_path TO "<schema>"`, the one schema alone; a statement
outside a transaction is wrapped in one of its own. `SET LOCAL` ends with
the transaction, so the connection returns to the pool as it left it, and
the runtime never sets a session's `search_path`. Nothing falls back to
`public`.

```ts
import { createOrm } from "@acme/shop-db-types/orm";

// One pool for every schema. One ORM per schema, kept.
const orm = createOrm(pool, { schema: "tenant_a", requireSchema: true });
```

A schema's name is lowercase letters, digits and underscores, begins with
a letter or an underscore, is at most 63 bytes, does not begin with `pg_`
and is not `information_schema`. `createOrm` throws the runtime's
`SchemaBindingError` for any other value, the empty string and a `schema`
member that is `undefined` among them, before any statement runs. With
`requireSchema: true` it also throws for options that name no schema. With
neither option the repositories run as they did.

| What reads the schema | Bound by |
| --- | --- |
| A repository's reads and writes, `orm.query`, `orm.exec`, a declared query, a behavior's command | `createOrm(pool, { schema })` |
| `orm.transaction`, and the savepoints nested in it | the same: the `search_path` is set once, after `BEGIN` |
| `enqueue`, a queue's claims, the identity store, the idempotency store | hand them `schemaPool(pool, schema)` from the runtime's `postgres` entry; an `enqueue` also takes the ORM, or a transaction of it |
| A queue's `slot`, which holds a session's advisory lock | refused: a bound pool gives no session, and throws `SchemaBindingError` |
| `LISTEN` for [subscriptions](/superschematic/guides/subscriptions/) | not bound: the listener's own client must reach Postgres itself, not the pooler, and a change in one schema wakes every schema's subscriptions, each answered from its own request's schema |
| SQLite and D1 | refused: SQLite has no schemas, and `createOrm` throws for `schema` |

**Extension schemas.** With the target schema alone on the path, an
extension installed in another schema, `public` among them, is not found:
a `pgcrypto` or `pg_trgm` function fails, and a `CITEXT` column compares as
text, with case, with no error. Name the schemas that hold the extensions,
after the target one:

```ts
// CREATE SCHEMA extensions; CREATE EXTENSION citext SCHEMA extensions;
const orm = createOrm(pool, { schema: "tenant_a", extensionSchemas: ["extensions"] });
// Each statement runs after SET LOCAL search_path TO "tenant_a", "extensions"
```

The path is the target schema, then each extension schema in the order
given, and nothing else: `public` may be listed and is never added, and
no list is the target schema alone, as before. A name that breaks the
schema rule, one named twice, one equal to the target and a list with no
target throw `SchemaBindingError` before any statement. A name the target
lacks resolves in an extension schema, so list a schema that holds
extensions alone, and give the migrate runner the same list
(`--extension-schema`), which refuses one that holds anything else.
`schemaPool(pool, schema, { extensionSchemas })` binds a pool the same way.

**The router, to a request.** `buildRequestRouter(bind, options)`, beside
`buildRouter` in `router.ts`, builds the same router with no
implementations and no repositories of its own. `bind` is called for each
request with its Hono context, and resolves what the request runs with:

```ts
import { HttpProblem } from "@superschematic/http-runtime";
import { buildRequestRouter } from "@acme/shop-storefront-api";

app.route("/", buildRequestRouter(async c => {
  const resolved = await gateway.resolve(c.req.raw);
  if (!resolved) throw new HttpProblem(404, "No such tenant", { code: "tenant_not_found" });
  const orm = ormFor(resolved.schema);
  return {
    implementations: implementationsOver(orm),
    orm,
    caller: { principal: { subject: resolved.user }, permissions: resolved.permissions },
  };
}, {}));
```

| Member | What it is |
| --- | --- |
| `implementations` | the API's `Implementations` for this request |
| `orm` | the repositories opened for the request's schema, which the table, behavior, graph and row feature operations run through |
| `tx` | a transaction the host opened around the request (`orm.transaction`), used in place of `orm`; each operation runs in a savepoint of it, and the host commits or rolls back |
| `caller` | `{ principal, permissions }`, the caller a gateway resolved and the permissions it holds now; `null` is no caller; left out, `authenticate` establishes the caller |

The binding is kept on the request's own context (`ctx.binding`), so no
request runs with another's. It fails closed:

- A binder that throws an `HttpProblem` answers it. Any other failure, and
  a binder that resolves to nothing, answers 500 and runs nothing.
- A request whose binding names no `implementations`, or no `orm` or `tx`
  for an operation that runs through the repositories, answers 500. The
  router's own `orm` option is never used in a binding's place.
- A caller with no subject answers 500, and `caller: null` answers 401 on
  a route that requires a caller.

`RouterOptions.bind` is the same binder on `buildRouter`, for a router
that keeps its own implementations and binds the rest. What a binding
does not carry stays the router's: its identity service, its idempotency
store, its access log and its graphs' facades. A multiplexed socket's
subscriptions have no Hono context to bind from, so a router with a binder
refuses them. The binder runs again for each request the router dispatches
in process, an MCP tool's call among them, so resolve from the request's
headers or the bindings.

A binding's caller passes the permission gate an authenticator's does
([A caller a gateway resolved](/superschematic/guides/auth-and-permissions/#a-caller-a-gateway-resolved)).
