---
title: Go
description: Install the CLI, write a schema, build it, and consume generated Go types and the Go SDK.
sidebar:
  order: 1
---

The CLI is a Go binary. Generated Go types, ORM, API and SDK are ordinary
Go modules whose paths come from `go_module_root` in
[superschematic.toml](/superschematic/reference/naming/). The ORM, the API
server and the SDK import the schema's Go types, so a DB schema (which
always gets the ORM) needs `outputs.types.go`, and so do a Go API server
and a Go SDK. The build refuses the config without it.

## Requirements

- Go 1.27.3 (`GOTOOLCHAIN=go1.27.3`).
- `CGO_ENABLED=1` and a C compiler. The compiler links
  [superscalar](https://github.com/parable-work/superscalar) through cgo
  against a static archive.
- Until superscalar publishes `go/vX.Y.Z` tags, you need that archive from
  source. `scripts/superscalar-dep.sh` in this repository builds it. In a
  project whose naming file names no superscalar checkout, a release of
  superschematic ships the archives it links instead:
  `eval "$(superschematic env)"` fetches them for your machine and sets
  `CGO_LDFLAGS` for a `go build` of the code it generated, and `stack dev`
  does the same for its builds
  ([`env`](/superschematic/reference/cli/#env-variable)).
- A generated ORM whose schema declares a
  [version graph](/superschematic/reference/version-graphs/) also imports the
  version-graph core's Go binding (`versiongraph_go_module`), which links
  the core's own static archive through cgo. Build it from a checkout with
  `scripts/versiongraph-archive.sh` and add the `-L` directory it prints to
  `CGO_LDFLAGS`, beside superscalar's. A `go.mod` replace line to the
  checkout (`paths.versiongraph_go`) finds the archive without the flag.
  The module's engine keeps a graph in Postgres (package `postgres`, over
  pgx) or SQLite (package `sqlite`, over `database/sql` and a driver you
  pick); see
  [The engine and its adapters](/superschematic/reference/version-graphs/#the-engine-and-its-adapters).

## Install the CLI

The CLI is `superschematic`: the core with the official extensions linked,
the gcp target, the Cloudflare DNS platform and target, the `embedded`
target and the Pulumi provisioner. It
is the Go module
`github.com/parable-work/superschematic/cmd/superschematic`.

`go install github.com/parable-work/superschematic/cmd/superschematic@<version>`
does not work. Every Go module in this repository carries `replace`
directives, to its sibling modules and to the TypeScript compiler fork the
frontend pins, and a release keeps them. `go install` at a version refuses
a module that has any.

Nothing is published yet. From `v0.1.0-alpha.1`, each release attaches the
binary for linux and darwin on x64 and arm64, as
`superschematic_<version>_<platform>.tar.gz` (`linux-x64`, `linux-arm64`,
`darwin-x64`, `darwin-arm64`). Until then, build it from a checkout:

```
export GOTOOLCHAIN=go1.27.3
eval "$(scripts/superscalar-dep.sh --export)"
cd cmd/superschematic
go build -trimpath -buildvcs=false -o ../../bin/superschematic .
```

`make setup && make build` does the same. The binary links superscalar's
static archive, so it runs without `CGO_LDFLAGS`; compiling the Go code it
generates still needs them (above).

`make cli` builds the binary, and the migration runner beside it, with no
Rust toolchain: where `cargo` is missing, `scripts/superscalar-dep.sh`
downloads superscalar's archive prebuilt, checks it against the digest
the checkout pins, and stages it where the build expects it (D82;
[a TypeScript project without Rust](/superschematic/install/typescript/#a-typescript-project-without-rust)).
`scripts/versiongraph-archive.sh` does the same for the version-graph
core's archive.

## Write a schema

A schemas root holds `superschematic.toml` and one directory per service
under `services/`. A service is `schema.config.ts` (or `.json` / `.yaml`)
plus `src/*.schema.ts`. This General schema declares a type and asks for
Go types:

`schemas/superschematic.toml` can be empty; missing keys keep the
[defaults](/superschematic/reference/naming/).

`schemas/services/catalog/schema.config.ts`:

```ts
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "catalog",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true }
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

Authoring packages (`@superschematic/schema-config`, `@superschematic/schema`,
`@superschematic/db`, `@superschematic/api`) are unpublished until the first
tag. Point TypeScript at the checkout with `tsconfig` paths, the same way
`examples/acme-schematic/schemas/tsconfig.base.json` does. After the tag:

```
npm install @superschematic/schema-config @superschematic/schema
```

## Build

```
superschematic build schemas/services/catalog
```

Output lands in `schemas/dist/` by default (`--out` overrides). Go types
for this service are the module `example.com/schemas/types/go/catalog`
under `schemas/dist/types/go/catalog`.

`[paths]` in the naming file points generated `go.mod` replace lines at a
checkout so you can compile before the modules are tagged. Its values are
relative to the parent of the schemas root; an absolute path is an error.
Leave the table out when you consume published modules: a release of
superschematic then pins the runtime modules in every generated `go.mod`
to its own tag, and the scalar library's Go module to the version it
links, each by a replace of every version, so each generated module
builds on its own from the module proxy. Go reads replace lines only from
the module it builds, so each generated `go.mod` also requires and
replaces every generated types module it reaches through another one: an
API whose auth DB takes a type from a General service replaces that
service's types module too.

## Consume generated types

```go
package main

import (
    "fmt"
    "log"

    types "example.com/schemas/types/go/catalog"
)

func main() {
    money, err := types.MoneyFromJSON([]byte(`{"amountCents":199,"currency":"USD"}`))
    if err != nil {
        log.Fatal(err)
    }
    if errs := money.Validate(); errs.HasErrors() {
        log.Fatal(errs)
    }
    fmt.Printf("%d %s\n", money.AmountCents, money.Currency)
}
```

`TypeFromJSON`, `TypeFromYAML` and `TypeFromMapStrict` are strict: they
refuse a key the type does not declare at any depth, in a nested type, a
list item, a map value or a union member, and name its path, as in
`json: unknown field "items[0].colour"`. A `@strictJSON` type's own
decoder lists the keys it declares after the one it refuses, as in
`decode FeedItem: unknown field "colour". Its fields are sku, name, price,
tags, attributes`. An `@allowUnknownFields` type
drops its undeclared keys instead, while a type nested in it still refuses
its own. A key that differs from a declared one in case alone is read, as
`encoding/json` reads it, and a `Generic.JSON` value keeps every key.
`TypeFromJSONNonStrict`, `TypeFromYAMLNonStrict`, `TypeFromMap` and
`json.Unmarshal` accept undeclared keys. `Validate` returns field-level
errors.

Decoding refuses a null list element, since a list element is never null:
`json.Unmarshal` into a generated type fails with
`decode <Type>: <field>[1]: null element` instead of putting the element
type's zero value in its place. A null list itself still decodes, to a nil
list or a null `InputField`.
[`go.list_null_elements`](/superschematic/reference/naming/#golist_null_elements)
`= "zero"` decodes a null element as the element type's zero value
instead.

An optional `Generic.JSON` field keeps null apart from absent. In an input
type it is an `InputField[GenericJSON]`, which already does. In any other
type it is a `*GenericJSON`: `nil` when the key is absent, and a pointer to
`GenericJSON("null")` when it is null, which `encoding/json` alone would
also leave `nil`. Encoding writes the pointer back as `null` and leaves out
a `nil` one. `To<Type>` carries an input's null over as the pointer. A
member of an update whose null clears its column is an `InputField[T]` too
([Null and a member left out](/superschematic/guides/client-sdks/#null-and-a-member-left-out)).

A union field decodes through its `<Union>Wrapper`, which picks the member
every language picks, by one structural predicate (`unionPickMember` in
`unions.go`). When every member marks the same field `@internalMetadata`,
that field's value names the only candidate. Otherwise the candidates are
the members whose fields include every payload key and whose tags the
payload does not contradict; a tag is a field that two or more members
declare with distinct string or enum defaults, such as
`kind: Default<TriggerKind, TriggerKind.NewMessage>`. When none of them
reads the payload, the candidates are the members whose tags the payload
allows, unknown keys tolerated. The first candidate that reads the
payload is the member, decoded once. A member reads it when the payload is an object, a `@strictJSON` member's holds no key the
member does not declare, each required field without a default is present
and not null, and each field present has its JSON kind at every list level
and in every map value, none of them null: an enum's value is one of its
values, a scalar's passes the scalar's validator (a UUID, a date, a
date-time), a nested object is one its type reads and an inner union one
some member reads. A field's own rules (a `min`, a `pattern`) take no part.
A payload no member reads is an error. `Validate`
checks the member a union field holds, so a member without its required
fields fails, and so does an absent required union or a nil union element
of a list or map.

The naming file's
[`go.tagged_union_decode`](/superschematic/reference/naming/#gotagged_union_decode)
`= "tag"` changes this for a discriminated union: its wrapper decodes the
member the discriminator names with `json.Unmarshal` into the member's
type, as the member decodes on its own, so a scalar field is held to its
Go type alone (any string for a `Network.Url`, any integer its Go type
holds for a `Generic.Int64`). `Validate` checks the member it holds and reports its
errors.

[`go.union_member_pick`](/superschematic/reference/naming/#gounion_member_pick)
`= "decode"` changes it for a union with no discriminator: its wrapper takes
the first member the payload's keys and tags allow that the payload decodes
into, so a payload missing a nested required field still picks its member,
and `Validate` names each missing field.

Encoding keeps an empty list apart from an absent one. An optional list is
left out when it is nil and written when it is `[]`, so a decoded payload
re-encodes with the same keys. A required list encodes nil as `[]`.

A generated enum lists its members with `Values()`, which returns a new
slice in schema declaration order. It is a method, so it also works through
the alias a module that imports the enum declares: `Stage("").Values()`
returns the same list in both modules. It matches Rust's `ALL`,
TypeScript's `Object.values`, and iterating a Python enum. `IsValid()`
checks membership. Decoding refuses a string the enum lacks, and a value
that is not a string, as every other language's decoder does: with the
`*json.UnmarshalTypeError` `encoding/json` gives a value of the wrong JSON
type, which names the enum and the value (`json: cannot unmarshal string
"purple" into Go value of type types.Shade`). It names no field:
`encoding/json` returns an `UnmarshalJSON`'s error as it is. A generated
route still answers with the value's path, which it finds itself. null
leaves the value as it was.

A required enum field that was never set holds "", which no reader takes
for a member, so the encoder leaves its key out (`omitzero`) instead of
writing "". Go therefore decodes what it encodes, including an object
nested in another one with only its key set, such as a related row read
by id alone. The absent key decodes as any absent key does: a field with
a `@default` takes the default, and a field without one stays unset,
which `Validate` reports as required. So a related row read by id alone
comes back with its defaulted enums at their defaults. Read only its key,
as its other fields were never read. A "" that arrives in a payload is
still refused.

A `Temporal.Duration` field holds a `time.Duration`, but is read from its
text as every validator reads it: the scalar's pattern and length, then
the scalar core, check the text, and a text they accept is the core's
value (`1.5ns` is 2ns, as the core rounds it). A text they refuse but
Go's own duration parser reads (`+1s`, `0`, a negative duration such as
the `-1h2m0s` Go writes) keeps Go's value, and `Validate` reports it at
its path by the rule it breaks, as the TypeScript and Rust validators do;
a reader that does not validate, an SDK reading a response or the ORM's
history, keeps the value. A text Go's parser refuses too (` 1s`, `1d`)
is a decode error naming the field, and so is a duration beyond what a
`time.Duration` holds, about 292 years (`2562047h1h`). A value set in Go
is checked as set.

An enum's members are part of the wire contract. A Go reader refuses a
member it does not know, as Rust and Python readers do, so adding a member
breaks an older Go client that receives it until it is regenerated,
removing or renaming one makes JSON stored with it (a JSON column, a
queue message, a version graph's history) unreadable, and a required enum
left unset in Go, which encodes as `""`, is refused by the reader.
Regenerate the Go clients with a new member before a server sends it, and
keep a member as long as stored data holds it. `superschematic migrate plan`
snapshots referenced enum wire values in the migration model and flags
member additions, removals, and wire-value renames with `compat`,
`destructive`, `api-breaking`, and `history` hazards.

The naming file's [`[go]`](/superschematic/reference/naming/#go) table
changes some of these shapes, for Go code that another compiler's output
shaped: a constant per declared limit (`limit_constants`), a pointer for
an optional field that must keep a stated `0`, `""` or `false`
(`optional_zero`), how an env loader reads a number scalar, the ORM's
relation filter names and default selection, an enum's `Title()` and
`Action()` from its members' comments (`enum_text_methods`), a package
of the schema's enums that has no cgo (`enums_package`), an enum decoder
that takes any string and leaves membership to `Validate` (`enum_json`),
an unset required enum written as `""` (`required_enum_omitzero`), a
method on each struct that lists its required JSON keys
(`required_keys_method`), the scalar library's own error, alone or
with the rule's, for a value that breaks a scalar's pattern, length or
range (`scalar_errors`), and a
DB schema's projection capture functions
(`[go.projection_capture]`). Every key defaults to the output this page
describes.

## Use the generated ORM

A DB schema always gets the Go ORM, the module
`example.com/schemas/orm/<name>` over pgx, which imports the schema's Go
types. [Database tables](/superschematic/guides/database-tables/) walks
its repositories, transactions and raw reads, and its
[read replica](/superschematic/guides/database-tables/#a-read-replica):
`ConnectWithPools(primary, replica)`, `db.ReadReplica()`, and
`db.ReadOnly()`, a scope with no write method (D150).

## Serve a generated API

An API schema with a Go API output writes the module
`example.com/schemas/api/<name>`. It needs `outputs.types.go` too: the
routes decode requests into the schema's Go types and the handler
interfaces take and return them. `RegisterRoutes` mounts its routes on a
chi router and calls your implementations.

An operation with an input type reads it from the JSON body. An operation
without one reads its other arguments from the JSON body object, each from
its own JSON value, through `runtime/http/go/bodyargs`. On `GET` they come
from the query string (below). In the body:

- A string, enum, UUID or timestamp argument takes a JSON string, a number
  a JSON number, an integer a JSON integer, and a boolean `true`
  or `false`. Any other JSON type is `type`: `"5"` is not a number, and
  `5` is not a string.
- A `Generic.JSON` argument takes any JSON value but null, and the
  implementation receives that value. An optional one also takes null:
  the implementation receives `GenericJSON("null")`, the JSON null token,
  apart from an absent one, which is `nil`
  ([null in an optional Generic.JSON](/superschematic/reference/json-scalars/#null-in-an-optional-genericjson)).
- A `Generic.StringMap` or `Geo.Location` argument takes a JSON object and
  an `Embedding.Vector` argument a JSON array; any other JSON type, the
  value's JSON text included, is `type`. superscalar then checks each
  JSON object on its own JSON, before the route decodes it, so an unknown,
  duplicate or missing key, which the Go value would drop, overwrite or
  read as 0, is refused under the core's name (`custom`, `range`,
  `parse`). See
  [JSON-valued scalars](/superschematic/reference/json-scalars/).
- An object-typed argument goes through its type's decoder, and its field
  errors nest under the argument's path.
- A union argument, alone, in a list or in a map, decodes into its
  `<Union>Wrapper`, which picks the member as a union field's does, and the
  implementation receives the member. A value that is not an object is
  `type`, and one no member reads `type` with "does not match the declared
  type"; the member's broken rules nest under the argument's path
  (`shape.radius`).
- A list is its JSON array and follows the
  [list rules](/superschematic/reference/arrays-of-arrays/#list-rules):
  `[]` satisfies a required list, `listMin` and `listMax` bound it, and a
  null element is `required` at `name[i]`.
- A map (`Record<string, T>`) is a JSON object, and the implementation
  receives a `map[string]T`. Each value follows the element rules at
  `name[key]`; a map of lists (`Record<string, T[]>`) has its elements at
  `name[key][i]`. A map travels only in the body: a map argument of a
  `GET` operation, or a map path or query parameter, fails the build.
- The scalar's own lengths, pattern and range, then the argument's own
  constraints, apply to a value and to every element; a value that fails
  is one error named by the rule it breaks (`minLength`, `maxLength`,
  `pattern`, `min`, `max`). An enum value outside the enum is `enum`, which
  its decoder refuses, and so is one in an object argument, at its path
  beside the object's other errors.

An implementation returns a list as `[]T`, a map (`Record<string, T>`) as
`map[string]T` (`map[string][]T` for a map of lists) and any other result
as `*T`. A nil list is sent as `[]` and a nil map as `{}`; a nil `*T` is
null.

A required argument that is absent or null is `required`; an optional one
is its zero value, but for the null of an optional `Generic.JSON`. The body
must be one JSON object, and its keys match the argument names exactly.
The route answers 400 with every error at once, keyed by path, as it does
for an input type's fields:

```json
{
  "type": "about:blank",
  "title": "Bad Request",
  "status": 400,
  "detail": "Validation failed",
  "code": "bad_request",
  "errors": {
    "labels[1]": [{ "validator": "required", "message": "required field" }],
    "links[0]": [{ "validator": "pattern", "message": "invalid format" }]
  }
}
```

An input type's body (`input: PlaceOrderInput`) is refused as every
generated server, Go, TypeScript and Rust, refuses it. A missing body is
"Request body is required" and one that is not JSON "Request body is not
valid JSON". A body the type refuses is "Request body does not match the
declared input": `details.reason` says why (`expected an object`,
`unknown fields: coupon`, `validation failed`, `does not match the
declared type`), and `errors` holds each field's errors by path. A
string an enum lacks, which the enum's decoder refuses, is `validation
failed` with `enum` at its path beside the other rules the body breaks, as
the TypeScript and Rust servers, which validate before they decode, answer
it: the route reads the body again with each such string replaced by one
of the enum's values (`bodyargs.DecodeRefusal`). The `data` part of a
multipart input is answered the same way, once its files pass their
fields' checks ([Files](/superschematic/guides/api-routes/#files)). Any other body the type's
decoder refuses, a value of the wrong JSON type among them, is `does not
match the declared type`. A top-level key the type does not declare is
refused, `unknown` at its key:

```json
{
  "type": "about:blank",
  "title": "Bad Request",
  "status": 400,
  "detail": "Request body does not match the declared input",
  "code": "bad_request",
  "details": { "location": "body", "reason": "unknown fields: coupon" },
  "errors": { "coupon": [{ "validator": "unknown", "message": "unknown field" }] }
}
```

On `GET`, a list argument is read from repeated keys and comma-separated
values (`?labels=a,b&labels=c` is `["a", "b", "c"]`) through
`bodyargs.QueryList`. Each item is trimmed and an empty one is dropped; no
item is an absent list, which is `required` when the argument is required.
`listMin` and `listMax` bound the items. Each item is read as its type's
JSON value (a number, an integer, a boolean as `strconv.ParseBool` reads
it, or a string) and then follows the element rules above at `name[i]`:
`?scores=1,x` is `type` at `scores[1]`, and `?ranks=0` breaks
`Ordering.Rank`'s `min` at `ranks[0]`. A list query parameter
(`QueryParam<T[]>`), on any method, is read the same way. An optional
single value that is absent reaches the implementation as its type's zero
value. Query validation names its rules as the body does: `minLength`,
`maxLength`, `pattern`, `min`, `max`, `listMin` and `listMax`.

A single number in the path or the query string, a path parameter, a
query parameter or an argument of a `GET` operation, that is `NaN`, an
infinity or past the range of a `float64` (`1e400`) is a 400 before the
implementation runs, with the field error `finite`, "must be a finite
number", at its name. An enum or a string-backed scalar in the path or a
query parameter is checked by its type's `Validate`, as an argument of a
`GET` operation is: a string the enum lacks is a 400 with `enum`,
"invalid enum value", at its name, not a value the implementation looks
up.

`openapi.json` describes a body argument, and a query parameter, as it
describes a field of an input type: the scalar's own constraints and the
argument's (`minLength`, `maxLength`, `pattern`, `minimum`, `maximum`)
sit on each value, the items of a list or the values of a map, and
`listMin` and `listMax` are `minItems` and `maxItems` on the list. A
query parameter's schema is never nullable: the parameter is present or
absent, which `required` says.

The naming file's [`[go_api]`](/superschematic/reference/naming/#go_api)
table changes these answers for clients written against another router:
it can keep an open input type's undeclared keys, read only a body's first
JSON value, read an optional input's empty body as `{}`, read body
arguments as one struct, and rename the validation code, the path
parameter text and the validators. Every key defaults to the answers
above, and the TypeScript and Rust routers do not read the table. The Rust
router reads [`[rust_api]`](/superschematic/reference/naming/#rust_api).

A `@rateLimit` with no key counts each client in the replica's memory
unless the API's config names a `rateLimitStore` or the router's
`Config.ClientRateLimits` shares the counts between replicas
([A per-client rate limit across replicas](/superschematic/guides/api-routes/#a-per-client-rate-limit-across-replicas)).

Who may call each route, and how the server learns who is calling, is in
[Auth and permissions](/superschematic/guides/auth-and-permissions/): an
API with `public: true` runs `Config.AuthMiddleware` on its protected
routes, and a schema with an `@requireService` or `@allowService` clause
adds `Config.ServiceAuthenticator`, a `serviceauth.Authenticator` from the
HTTP runtime, which `Config.Validate` requires. A handler reads the
calling service with `serviceauth.CallerFromContext(ctx)`. In a stack,
`main.go` builds it from the API's callers field, whose variables the
API's `values-schema.json` lists for a deployment outside a stack, even
for an API with no other configuration. A server that serves an
API with a clause and calls it from another API it serves also generates
a loopback key at start, `serviceauth.NewLoopback`, whose token its client
of that API sends to the server's own loopback URL, and which the
authenticator accepts as the server itself
([Service callers](/superschematic/guides/auth-and-permissions/#service-callers)).

An operation declared `@manualRouteRegistration` answers with a handler
you write, for a response the JSON envelope cannot hold, such as a file
or a stream. `Config` gains `ManualRoutes`, a `*ManualRoutes` with an
`http.Handler` per such operation, named by its namespace and operation
(`OrderExportOrder`). With it set, `RegisterRoutes` mounts each handler
at its operation's route behind the middlewares the route would have as
any other: the request log, the auth middleware of a route that needs a
caller, the webhook verifier, the rate limit, the body limit, the service
step, the permission check, the payload decryptor and the timeout. A nil
handler answers 501. Without it, `RegisterRoutes` mounts none, and you
mount each route on the router yourself. The namespace's interface keeps
a method for the operation, which a route mounted from `ManualRoutes`
does not call.

In a [stack](/superschematic/guides/stacks/#the-generated-server), the
server's `main.go` sets `ManualRoutes` from your implementation's
`NewManualRoutes(deps)`, of the generated `ManualRoutesConstructor`'s
signature, which the scaffold writes with a handler per operation that
answers 501:

```go
func NewManualRoutes(deps api.Deps) (api.ManualRoutes, error) {
	return api.ManualRoutes{
		OrderExportOrder: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/csv")
			fmt.Fprintf(w, "id,region\n%s,%s\n", chi.URLParam(r, "id"), deps.Config.FulfillmentRegion)
		}),
	}, nil
}
```

A stack's build fails on an implementation that declares no
`NewManualRoutes` while its API declares a manual route, and says what to
add.

The platform features of D152 to D159, runtime providers, references and
attachments, recurrence and the calendar, search across tables,
notifications, outside parties and agent runs, were built in TypeScript
first. The Go runtime, the ORM and the generated server now serve them
too, on Postgres and on a SQLite file, and the generated server builds
them into its `Deps`; the table at the top of each guide says what is
left in Go
([Runtime providers](/superschematic/guides/runtime-providers/),
[Notifications](/superschematic/guides/notifications/),
[Outside parties](/superschematic/guides/parties/),
[Agent runs](/superschematic/guides/agent-runs/)).

### On a SQLite file

An API's `Deps.DB` is an `orm.DatabaseInterface`, the ORM of its
database's first dialect (D116). When the database's DB service lists
`sqlite` first, a stack's Go server and job open the database's SQLite
file, which `stack dev` keeps under the environment's state directory and
names as `<FIELD>_URL=sqlite:<path>`, with the HTTP runtime's
`sqlitefile.Open`, and `Deps.DB` is the ORM's `SQLiteDatabase` over it.
The identity store and the `@idempotent` keys run on the same file.
Written against the interfaces, one implementation runs on either
dialect: a transaction's `ExecContext` and `QueryContext` run raw SQL on
SQLite, where `Exec` and `Query`, which answer pgx's types, are
Postgres's ([Go on SQLite](/superschematic/guides/database-tables/#go-on-sqlite)).
A generated Go worker opens the file too and claims its queue there
(#717): an app's `@worker` through the ORM's `New<Queue>SQLiteQueue`, a
table's behavior worker over the `SQLiteDatabase`, and the runtime's own
queues, the notifier's, the run requests', the dispatcher's and a
`@searchable` table's, through the generated wiring, as on Postgres. A
queue on SQLite has no drain slots and no next due time (D145): a worker
in drain mode stops once its queues are idle. The build refuses a worker
whose queue's message the SQLite queue client cannot hold.

## Consume a generated SDK

An API schema with `outputs.sdk.go` enabled writes
`example.com/schemas/sdk/go/<name>`. It needs `outputs.types.go` too: the
SDK's methods take and return the schema's Go types, and the build refuses
the config without them. Construct the client with `New`:

```go
sdk, err := catalogsdk.New(catalogsdk.SDKConfig{
    BaseURL: "https://api.example.com",
    Auth:    &catalogsdk.AuthConfig{Token: token},
})
```

`AuthConfig.Token` is static. `GetToken` is asked per request, with the
call's context, when no static token is set, and `RefreshToken` runs once
after a 401. `SDKConfig.ServiceCredential` is the calling service's own
credential
([D37](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d37-a-service-caller-beside-the-end-user-admitted-per-operation)):
its `Token(ctx, fresh)` returns it, a `serviceauth.TokenSource` of the
HTTP runtime among others, and the SDK sends `Bearer <token>` in
`Service-Authorization`, or in each of `Headers`, on every request. A 401
whose code is `service_unauthorized` calls `Token(ctx, true)` once and
retries, without the end-user refresh. A server forwards its own caller by
setting `GetToken` to `serviceauth.ForwardedToken`, which reads the token
of the request on the call's context.

`SDKConfig.Client`, a `*ClientIdentity`, names the app the SDK runs in,
which it sends as `X-Client-Version`
([The client's name and version](/superschematic/guides/client-sdks/#the-clients-name-and-version)).
A method of an `@idempotent` operation sends an `Idempotency-Key`, the one
`runtime.WithIdempotencyKey(ctx, key)` puts on the call's context or a
fresh UUID
([An idempotency key](/superschematic/guides/client-sdks/#an-idempotency-key)).

The clients of an SDK package share one transport, `SharedTransport()`,
which keeps an idle connection for 30 seconds (`DefaultIdleConnTimeout`),
and for half of the time a server states in the `Keep-Alive: timeout=N`
header of an HTTP/1 response once that is less, so a client writes no
request to a connection the server is closing. `SDKConfig.Transport` is a
transport of your own, which the SDK never changes; one that wraps a
transport wraps `SharedTransport()` to keep the rule
([Idle connections](/superschematic/guides/client-sdks/#idle-connections)).

The client has one field per namespace. Operation sets that share a
namespace share a field: `ProductQueries` and `ProductMutations` are both
the `product` namespace, so their methods are on `ProductNamespace`
(`sdk.ProductNamespace.GetProduct(ctx, id)`). `examples/acme-shop/go` has a
tested client, walked through in
[Serve and call it from Go](/superschematic/first-project/go-api/), and
`examples/acme-schematic` a full API plus auth provider.

An operation without an input type takes its body arguments as one input
struct. A map argument is a `map[string]T` field (`map[string][]T` for a
map of lists), as the route takes it, and is sent as a JSON object; an
optional one is left out when it is nil. Before the request, a nil
required map is `required`, a nil list value is `required` at
`name[key]`, and each value or list element runs its own validation at
`name[key]` or `name[key][i]`. A union argument is validated through its
`<Union>Wrapper`, as the member it holds: a nil one is `required`, and the
member's errors nest under the argument's path (`payment.number`), or
`name[i]` for an element of a list. An input's union fields are checked
by the input's `Validate`.

A method returns the response as the schema's Go type: `[]T` for a list
and `map[string]T` for a map (`map[string][]T` for a map of lists). A
union response decodes through its `<Union>Wrapper`, element by element
and key by key, and an element the union cannot read, or a null one, is
an error. A null list or map returns nil, and so does a `Nullable<T>` of a
union that answers null; a required union that answers null is an error.

A response outside 2xx returns an `*APIError`, or a type that embeds one:
`*AuthenticationError` for 401, `*AuthorizationError` for 403 and
`*RateLimitError` for 429. Each of the three unwraps to its
`*APIError`, so `errors.As(err, &apiErr)` finds every HTTP answer. A
`*NetworkError` does not unwrap: `errors.As` finds no `*APIError` behind a
request that never reached the server. `Message` is the problem's `detail` (or an
older body's `error` or `message`), `Code` is its `code` and
`StatusCode` the HTTP status. `Error()` joins them:
`order 7 has already shipped (code: ORDER_SHIPPED, status: 409)`, or
`<message> (status: <status>)` when the response has no code.
`ValidationErrors` holds the problem's field errors, its `errors` member
by field name, a nested field's under its name, as a validation 400
writes them; it is nil when the answer has none.
