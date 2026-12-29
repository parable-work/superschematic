---
title: Standalone bundle and MCP manifest
description: outputs.api.standalone on a TypeScript API, the artifacts its bundle.ts writes (bundle.mjs, openapi.json, mcp-manifest.json, the WebAssembly modules and artifacts.json), why the same schema gives the same bytes, and the shape of each JSON document.
sidebar:
  order: 5
---

A host that compiles a schema into artifacts it stores by digest, and loads
into a Node.js process or hands to an MCP gateway, needs no stack and no
server entrypoint. `outputs.api.standalone` writes what it needs: one ES
module that holds the API, and two documents that describe it without
running it.

| Artifact | What it is |
| --- | --- |
| `bundle.mjs` | The API's generated package, its database's repositories and the runtime they run on, as one ES module for Node 24 and later. It imports Node's own modules and nothing else. |
| `*.wasm` | Each WebAssembly module the bundle reads, which it finds beside itself: the scalar library's, the behaviors' core when a table composes a behavior, the version graph's when the database declares a graph, the formula evaluator's engine when a formula gives its source. |
| `openapi.json` | The API's OpenAPI document. |
| `mcp-manifest.json` | The API's MCP tools, with what a gateway needs to list and run them. |
| `artifacts.json` | Every file above with its size and its SHA-256 digest. |

The same schema gives the same bytes, and so the same digests, wherever and
whenever it is built ([below](#the-same-bytes-for-the-same-schema)).

## Turn it on

In the API's `schema.config.ts`:

```ts
outputs: {
  types: { [TargetLanguage.TypeScript]: { enabled: true } },
  api: { enabled: true, language: "TYPESCRIPT", mcp: true, standalone: true }
}
```

`standalone` is off unless set, and an API without it builds what it built
before. A TypeScript API alone takes it: the config of an API in another
language is refused, naming the switch. `mcp` is its own switch: the
manifest lists the tools either way, and says whether the API's own router
serves them ([`endpoint.served`](#mcp-manifestjson)).

The bundle opens a Postgres database. An API whose database lists `sqlite`
first in `outputs.sql.dialects` is refused.

## What the build writes

`superschematic build` writes the API's standalone package at
`<out>/standalone/<service>`, a member of the output root's workspace:

| File | What it is |
| --- | --- |
| `entry.ts` | The module the bundle is built from. It re-exports the API's package and the namespaces [below](#bundlemjs). |
| `bundle.ts` | The script that bundles it. |
| `formulas.ts` | The formula evaluator's module, when a [formula gives its source](/superschematic/guides/formulas/#give-a-formula-its-source). |
| `openapi.json`, `mcp-manifest.json` | The two documents, as `bundle.ts` copies them. They are complete before anything is bundled. |
| `package.json` | The package, `<scope>/<service>-standalone`, which depends on the API's package, its database's types and the runtime. |

The build removes the directory when the switch is turned off.

## Build the artifacts

After the workspace's install, from the standalone package:

```sh
cd <out> && bun install --frozen-lockfile
cd standalone/<service>
bun bundle.ts <dir>      # writes the artifacts into <dir>, a new or empty directory
bun bundle.ts --check    # builds them in a temporary directory, then removes it
```

`bundle.ts` refuses a directory that holds a file, so every file in `<dir>`
is the build's. It fails, writing no `artifacts.json`, when the bundle
would import a module Node does not have, or would hold a path of the build.

Bun writes the bundle, so the script runs on one Bun: the version the
build pins, which is `BUN_VERSION` in the compiler's `tools.env`. Under
another it stops and names both. `--any-bun` builds with the Bun at hand;
`artifacts.json` then states that version, and the digests are that Bun's.

## `bundle.mjs`

The bundle exports everything the API's generated package exports, by the
names the package gives them: `buildRouter`, `operationSpecs`, and whatever
else its index exports for the schema (`loadEnvConfig`, `tableOperations`,
the behavior workers' queues). `entry.ts` re-exports the package whole, so
a later build that adds an export to the package adds it to the bundle.
Beside them it exports these namespaces:

| Namespace | What it holds | When |
| --- | --- | --- |
| `orm` | the database's repositories; `orm.createOrm(pool)` opens them | the API has a database whose types write repositories |
| `graphs` | the facade of each [version graph](/superschematic/reference/version-graphs/) of the database, such as `graphs.RecipeGraph` | the database declares a graph |
| `formulas` | the formula evaluator: `formulas.openFormulaEvaluator()` makes the one `orm.createOrm` takes | a table of the database gives a formula its source |
| `runtime` | the HTTP runtime's root entry: `createLogger`, `HttpProblem`, the request context | always |
| `hono` | the runtime's Hono entry: `errorHandler`, `notFoundHandler` | always |
| `postgres` | the runtime's Postgres entry: `connectPostgres`, the queues | the API has a database |
| `versiongraph` | the version graph's Postgres client: `versiongraph.pgPool(pool)`, which a facade is built over | the database declares a graph |
| `worker` | the runtime's worker entry: `runWorkers`, which runs a worker's queues, a behavior worker's among them | always |

`artifacts.json` lists the names the bundle exports
([`bundle.exports`](#artifactsjson)).

The runtime is in the bundle once. Build the API's `Deps` and its router
with these namespaces, not with a second copy of the runtime installed
beside the bundle: a second copy has a request context and a tenant scope
of its own, which the bundle's routes do not read.

The bundle holds no implementation. The host passes the operations it
writes to `buildRouter`, as a server's entrypoint does; an API whose every
operation the build serves ([table
operations](/superschematic/guides/api-routes/#operations-the-build-serves),
behavior operations) needs none.

```js
import { readFile } from "node:fs/promises";

// dir holds the artifacts, wherever the host put them.
const artifacts = JSON.parse(await readFile(`${dir}/artifacts.json`, "utf8"));
const api = await import(`${dir}/${artifacts.bundle.file}`);

const pool = await api.postgres.connectPostgres({ url: process.env.DATABASE_URL });
const orm = api.orm.createOrm(pool);
const router = api.buildRouter(implementations, { authenticate, orm });

const response = await router.fetch(new Request("https://api.example.com/api/teams"));
```

An API that serves a version graph's operations takes each graph's facade
too, built from the bundle's own exports:

```js
const recipe = new api.graphs.RecipeGraph(api.versiongraph.pgPool(pool));
const router = api.buildRouter(implementations, { authenticate, orm, graphs: { recipe } });
```

An API whose database gives a [formula its
source](/superschematic/guides/formulas/#give-a-formula-its-source) takes
the evaluator where its repositories open. Make one evaluator for the
process. `formulasCaller` names who settles, and a generated server
settles as `<api>/Formulas`:

```js
const formulas = await api.formulas.openFormulaEvaluator();
const orm = api.orm.createOrm(pool, { formulas, formulasCaller: { subject: "order-api/Formulas" } });
```

Repositories opened without one leave such a formula stale, for your
implementation to settle.

### The WebAssembly modules

Four packages load a WebAssembly module: the scalar library, the
behaviors' core, the version graph's core and the formula evaluator. Their
Node builds look for a native addon or a file inside the package, which a
bundle that has been moved no longer has. The bundle takes the build of
each that imports its module as a file, and `bundle.ts` turns the import
into a read of that file beside the bundle:

```js
new WebAssembly.Module(readFileSync(new URL("./superscalar_wasm_bg.wasm", import.meta.url)))
```

So the bundle reads each module from the directory it is imported from,
once, as it is imported, and never from the directory it was built in.
`artifacts.json` lists the modules a bundle reads under `assets`. Keep each
beside `bundle.mjs` under the name listed. A bundle with a module missing
fails as it is imported, naming the file.

## The same bytes for the same schema

Two builds of one schema, in two directories and at two times, write the
same `bundle.mjs`, `openapi.json`, `mcp-manifest.json`, WebAssembly modules
and `artifacts.json`, byte for byte. An artifact is a function of the
schema, the compiler, the lockfile of the output root's workspace and the
pinned Bun; nothing else reaches one.

- No time and no random identifier is written into any of them.
- `bundle.mjs` has no source map and no comment, so it names no file of
  the build. `bundle.ts` checks it for a path of the output root before it
  writes `artifacts.json`.
- Nothing of the build's environment is written into the bundle: no
  variable is read into it as it is built.
- The bundle is minified for whitespace and syntax alone. Every name stays
  what the source calls it, so a stack trace reads.
- The JSON documents are written with every object's keys sorted, two
  spaces of indentation and one trailing newline.
- A WebAssembly module is its package's file, copied as it is.

A digest moves when the schema changes, when the compiler or a runtime
package is another version, or when the lockfile resolves a dependency to
another version. Install with `--frozen-lockfile`.

## `artifacts.json`

Written by `bundle.ts`, last, beside the files it lists. A host verifies
the set by digest from it.

```json
{
  "artifactsVersion": 1,
  "assets": [
    {
      "bytes": 2373367,
      "file": "superscalar_wasm_bg.wasm",
      "sha256": "ce84ee97297f69b5fb9f6219049b623535577041971160a0c3fb024ab218c54a"
    }
  ],
  "bundle": {
    "bytes": 2064227,
    "exports": ["buildRouter", "hono", "loadEnvConfig", "operationSpecs", "orm", "postgres", "runtime", "worker"],
    "file": "bundle.mjs",
    "sha256": "bee040905e93fc40fa32d170c1ba94a65c66d5eb98569a6f17bde71c380d3352"
  },
  "bundler": { "name": "bun", "version": "1.4.2" },
  "manifest": {
    "bytes": 240903,
    "file": "mcp-manifest.json",
    "sha256": "d86915a663765a24b7fe68a22813964fe5fe00956bd4d4e95b80f1930cb89bff"
  },
  "node": ">=24",
  "openapi": {
    "bytes": 180760,
    "file": "openapi.json",
    "sha256": "01b9f13cd27650b37ff6eb8b80d0e0a5cf4d38e154fd38bddd4ba30d4e7a15b6"
  },
  "service": "tracker-api"
}
```

| Key | Value |
| --- | --- |
| `artifactsVersion` | `1`. A key added keeps it; a key renamed, removed or given another meaning raises it. |
| `service` | the API |
| `node` | the Node the bundle runs on, as a range |
| `bundler` | the bundler and its version |
| `bundle`, `openapi`, `manifest` | each file: its name, its size in bytes and the SHA-256 digest of its bytes, in lowercase hex. `bundle.exports` is the names the bundle exports, sorted. |
| `assets` | the WebAssembly modules the bundle reads beside itself, sorted by name, each as a file; empty when it reads none |

The digests are in a file of their own and not in the manifest. The
manifest is written by the build, before there is a bundle, and is a
function of the schema's tools alone: its own digest moves when a tool
does, and not when the runtime is bumped.

## `openapi.json`

The document the API's package serves at `GET /api/openapi.json`, with
every [OpenAPI hook](#what-an-extension-adds)'s edits, written in the
canonical form above. It is OpenAPI 3.0.3. `info.version` and the one
`servers` entry are the placeholders `__OPENAPI_VERSION__` and
`__OPENAPI_BASE_URL__`: they are a running service's to state, and the
router fills them from its options when it serves the document.

## `mcp-manifest.json`

The API's MCP tools as a host reads them without running the bundle. Its
tools are the table the API's router serves
([An API's MCP endpoint](/superschematic/reference/mcp-tools/#an-apis-mcp-endpoint)):
the build writes `mcp.ts` and the manifest from one list, in one order, so
`tools/list` and the manifest name the same tools with the same titles,
descriptions, annotations, `_meta` and argument schemas.

```json
{
  "manifestVersion": 1,
  "service": "orders-api",
  "endpoint": { "served": true, "path": "/api/mcp", "requiresAuth": true },
  "tools": [
    {
      "name": "update_order",
      "title": "Update an order",
      "description": "Changes an order's note when its revision still matches.",
      "annotations": { "readOnlyHint": false, "destructiveHint": true, "idempotentHint": false },
      "_meta": {
        "invocationPolicy": "ask",
        "superschematic/boundaries": { "confirmationRequired": true, "requiredPermissions": ["orders.write"] },
        "superschematic/operation-guidance": { "useWhen": "", "doNotUseWhen": "", "success": "", "errors": [] }
      },
      "operation": {
        "key": "updateOrder",
        "operationId": "OrderUpdateOrderHandler",
        "method": "PATCH",
        "path": "/api/orders/{id}",
        "arguments": [
          { "key": "id", "in": "path", "name": "id" },
          { "key": "revision", "in": "body", "name": "revision" },
          { "key": "note", "in": "body", "name": "note" }
        ],
        "requiresAuth": true,
        "requiredPermissions": ["orders.write"]
      },
      "boundaries": { "confirmationRequired": true, "requiredPermissions": ["orders.write"] },
      "confirmation": {
        "required": true,
        "argument": "confirmationToken",
        "policy": { "key": "invocationPolicy", "value": "ask" }
      },
      "idempotency": { "header": "Idempotency-Key", "argument": "idempotencyKey", "required": false, "ttlSeconds": 86400 },
      "replay": { "mode": "compare_and_swap", "idempotencyKeyPointers": [], "expectedRevisionPointers": ["/revision"] },
      "inputSchema": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "id": { "type": "string", "description": "id parameter", "pattern": "^...$", "x-superschematic-scalar": "Identity.UUID" },
          "note": { "type": ["string", "null"], "description": "A string value" },
          "revision": { "type": "number", "description": "A numeric value" }
        },
        "required": ["id", "revision"]
      },
      "inputSchemaDigest": "sha256:3a7a5f56db6c146b0d3870be165bf7dee89766c877091d99404bbbf26cd2d29b",
      "modelInputSchema": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "id": { "type": "string", "pattern": "^...$" },
          "note": { "type": ["string", "null"] },
          "revision": { "type": "number" }
        },
        "required": ["id", "revision"]
      },
      "extensions": { "tool": {}, "mcp": {}, "audit": {} },
      "openapiExtensions": { "x-superschematic-docs": { "capability": "orders.update" } }
    }
  ],
  "events": [],
  "omitted": [],
  "openapiExtensions": {}
}
```

The file itself is in the canonical form, its keys sorted; the example
orders them for reading.

### The document

| Key | Value |
| --- | --- |
| `manifestVersion` | `1`. A key added keeps it; a key renamed, removed or given another meaning raises it. |
| `service` | the API |
| `endpoint.served` | whether the API's own router serves the tools (`outputs.api.mcp`). The tools are listed either way. |
| `endpoint.path` | where it serves them, `/api/mcp` |
| `endpoint.requiresAuth` | whether the endpoint needs a caller: the API authenticates, or a route of it needs one |
| `endpoint.instructions` | `outputs.api.mcpInstructions`; absent without one |
| `tools` | the tools, in the order `tools/list` answers them |
| `events` | the endpoint's [MCP event](/superschematic/reference/mcp-tools/#mcp-events-iomodelcontextprotocolevents-sep-3415) definitions: `name`, `description`, `inputSchema`, `payloadSchema`, `deliveryModes` |
| `omitted` | the visible tools the endpoint leaves out, each `{ name, reason }`: one that uploads a file, one whose payload is encrypted |
| `openapiExtensions` | the `x-` keys at the root of `openapi.json` |

### A tool

| Key | Value |
| --- | --- |
| `name` | the tool's handle |
| `title`, `description` | the `@docs` title and description |
| `annotations` | `readOnlyHint`, `destructiveHint`, `idempotentHint` |
| `_meta` | what `tools/list` answers: the declared `_meta`, the guidance, the invocation policy under its key, `superschematic/limits` and `superschematic/boundaries` when the tool has them, and what a tool hook added |
| `operation` | the route a call runs through ([below](#the-operation-binding)) |
| `confirmation` | whether the endpoint runs the tool only once the person confirms the call ([Confirming a tool that asks](/superschematic/reference/mcp-tools/#confirming-a-tool-that-asks)): `required`; `argument`, the argument the confirmation token comes back in, present when it is required; and `policy`, the invocation policy's key and the tool's value |
| `idempotency` | the operation's `@idempotent` ([A key for a call that runs once](/superschematic/reference/mcp-tools/#a-key-for-a-call-that-runs-once)); absent without one. `header` is the header a request carries the key in; `argument` the argument the endpoint takes it in, absent when an argument of the operation's own has the name; `required` whether a call needs a key; `ttlSeconds` how long a key's answer is kept. |
| `replay` | the `@docs` replay contract: `mode` (`read_only`, `idempotent`, `compare_and_swap`, or empty for an operation that declares none), `idempotencyKeyPointers` and `expectedRevisionPointers`, JSON pointers into the arguments |
| `autonomy` | the operation's `@autonomy`: its class and its mode; absent without one |
| `task` | the operation's `@mcp({ task })`; absent without one |
| `limits` | the limits the schema declares for the tool (#1132): `rateLimitPerMinute` and `rateLimitKey` from `@rateLimit`, `timeoutSeconds` from `@timeout`, `maxBodyBytes` from `@bodyLimit`, and `taskTtlSeconds` and `taskPollIntervalMs` from a declared `@mcp({ task })`; absent when it declares none. The same object is the tool's `_meta` `superschematic/limits` unless the declared `_meta` holds that key. |
| `boundaries` | why the tool may refuse or wait (#1132): `autonomyClass` and `autonomyMode` from `@autonomy`, `confirmationRequired` when the endpoint runs it only once the person confirms, `requireOwnership` from `@requireOwnership`, and `requiredPermissions` from `@requirePermission`; absent when none applies. It is also the `_meta` `superschematic/boundaries` unless the declared `_meta` holds that key. |
| `inputSchema` | the full JSON Schema of the tool's arguments: the contract a call is validated against, with the vendor keys (`x-superschematic-scalar`, a reference, a search or sort mark) |
| `inputSchemaDigest` | the digest `tools/schema.json` states for the tool's parameters |
| `modelInputSchema` | the concise schema a model is shown: a shape used twice written once under `$defs`, no description that only restates a name, and no vendor key |
| `modelInputSchemaFull` | present only when the naming file sets `model_input_schema_budget` and `modelInputSchema` abbreviates a shape to fit it: every abbreviated shape spelled out |
| `extensions` | the keys the extensions' tool hooks add to the tool's entries in the tool documents, by place: `tool`, `mcp`, `audit` |
| `openapiExtensions` | the `x-` keys of the tool's operation in `openapi.json` |

`inputSchema` lists the arguments of the tool's own. When the endpoint
lists the tool it adds two more, which the manifest states apart so that a
gateway adds them the same way: `idempotency.argument`, a string of 1 to
255 printable ASCII characters, required when `idempotency.required` is;
and `confirmation.argument`, a string.

### The operation binding

`operation` is what a gateway needs to run a call as a request to the
router, with the caller's credentials:

| Key | Value |
| --- | --- |
| `key` | the operation's key in the bundle's `operationSpecs` |
| `operationId` | its `operationId` in `openapi.json` |
| `method`, `path` | the route, with a `{name}` for each path parameter |
| `arguments` | where each argument goes: `key` is the argument, `in` is `path`, `query`, `body` or `filter`, and `name` is the parameter or body member it is sent as. A `filter` argument is an object, sent as `name[field]` and `name[field][op]` query parameters. |
| `requiresAuth` | whether the route needs a caller |
| `requiredPermissions` | the permissions it requires of the caller |

The API's own endpoint lists a caller the tools they may call. A gateway
that lists every tool leaves the check to the route, which refuses.

## What an extension adds

An extension reaches both documents through the registry's two hooks, with
no change to the core:

- A [tool hook](/superschematic/reference/mcp-tools/#rules-an-extension-adds)'s
  `Edit` adds entries to a tool's `_meta`. They are in the manifest's
  `_meta` and in what `tools/list` answers. Its `Entry` adds keys to the
  tool's entries in the tool documents; the manifest carries them under
  `extensions.tool`, `extensions.mcp` and `extensions.audit`.
- An OpenAPI hook's `Edit` writes `x-` keys in the OpenAPI document. The
  ones on an operation are in its tool's `openapiExtensions`, the ones at
  the document's root in the manifest's, and all of them in `openapi.json`.

```go
r.RegisterOpenAPIHook(registry.OpenAPIHook{
    Name: "catalog-openapi", Extension: "catalog",
    Edit: func(_ *ir.Schema, doc map[string]any) error {
        doc["x-acme-gateway"] = map[string]any{"catalog": "tracker"}
        return nil
    },
})
```

A build with no extension writes empty objects in those places.
