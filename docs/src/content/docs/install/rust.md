---
title: Rust
description: Install the CLI, write a schema, build it, and consume generated Rust types and the Rust SDK.
sidebar:
  order: 4
---

Generated Rust types are a crate of serde structs. A generated API can be a
Rust axum crate; a generated SDK is a Rust HTTP client. Crate names come
from `rust_crate_prefix` in
[superschematic.toml](/superschematic/reference/naming/).

## Requirements

- Rust 1.99.0 (`tools.env`, `RUST_VERSION`). Needed to build the
  superscalar archive the CLI links, and to compile generated crates.
- The [CLI](/superschematic/install/go/).

The HTTP runtime generated servers import is
`superschematic-http-runtime`. It is unpublished until the first tag;
`[paths].http_runtime_rust` points generated `Cargo.toml` path
dependencies at `runtime/http/rust` in a checkout.

A types crate's validators call `superschematic-schema-runtime`, also
unpublished until the first tag; `[paths].schema_runtime_rust` points it
at `runtime/schema/rust` in a checkout.

A types crate whose schema declares a
[version graph](/superschematic/reference/version-graphs/#use-the-engine-from-rust)
depends on the engine `superschematic-versiongraph-engine`, also
unpublished; `[paths].versiongraph_rust` points it at
`runtime/versiongraph/rust-engine` in a checkout. Its Postgres adapter's
client is the default `tokio-postgres` feature, and its SQLite adapter's,
over rusqlite with a bundled SQLite, the `rusqlite` feature, which is off
by default
([The engine and its adapters](/superschematic/reference/version-graphs/#the-engine-and-its-adapters)).

## Install

The CLI install is on the [Go](/superschematic/install/go/) page. From
`v0.1.0-alpha.1`:

```
cargo add superschematic-http-runtime
```

Generated types and SDK crates are yours to publish. Until then, depend on
them by path from `schemas/dist/`.

## Write a schema

`schemas/services/catalog/schema.config.ts`:

```ts
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "catalog",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Rust]: { enabled: true }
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

## Build

```
superschematic build schemas/services/catalog
```

Rust types land under `schemas/dist/types/rust/catalog` as the crate
`schemas-catalog-types` (default prefix `schemas-`). Add a path
dependency:

```toml
[dependencies]
schemas-catalog-types = { path = "schemas/dist/types/rust/catalog" }
```

## Consume generated types

```rust
use schemas_catalog_types::Money;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let money: Money = serde_json::from_str(
        r#"{"amountCents":199,"currency":"USD"}"#,
    )?;
    println!("{} {}", money.amount_cents, money.currency);
    Ok(())
}
```

Structs implement `Serialize` and `Deserialize`. The generator writes each
impl out in full rather than deriving it, so a generated crate depends on
`serde` without its `derive` feature and compiles no proc macro for it.
JSON field names stay as the schema spelled them (`amountCents`); Rust
fields are snake_case (`amount_cents`). An enum is a Rust enum that
derives `Copy`, `Eq`, `Hash`, `PartialOrd` and `Ord`, ordered as the
schema lists its values, so it keys a `BTreeMap` and sorts (#837). A name that is a Rust keyword is a raw identifier
(`r#type`), except `crate`, `self`, `Self` and `super`, which cannot be and
take a trailing underscore (`self_`). The SDK's methods and fields and the
server's argument fields follow the same rule. Scalars are aliases onto
the `superscalar` crate.

A `Generic.JSON` field is a `serde_json::Value` that decodes through
superscalar's lossless adapter
(`superscalar::scalars::json_scalar::serde::deserialize`), so a number
keeps the digits it was written with. For that, the superscalar crate turns
on serde_json's `arbitrary_precision` feature, which Cargo applies to every
crate in the build that uses serde_json. An optional one is an
`Option<serde_json::Value>` that keeps null apart from absent: a null
reads as `Some(Value::Null)` and is written back as `null`, and an absent
key is `None`, which is left out
([null in an optional Generic.JSON](/superschematic/reference/json-scalars/#null-in-an-optional-genericjson)).
Any other member whose null says something, as an update's clears a column,
is an `Option<Option<T>>`, `Some(None)` for the null
([Null and a member left out](/superschematic/guides/client-sdks/#null-and-a-member-left-out)).

A union is an enum with one variant per member. Its `Deserialize` picks
the member every language picks, by one structural predicate
(`validators::pick_union_member`), and serde decodes the payload once as
that member. When every member marks the same field `@internalMetadata`,
that field's value names the only candidate. Otherwise the candidates are
the members whose fields include every payload key and whose tags the
payload does not contradict, a tag being a field that two or more members
declare with distinct string or enum defaults; when none of them reads the
payload, the members whose tags the payload allows. The first candidate
that reads the payload is the member. A member reads it when the payload is an object, a `@strictJSON` member's holds no key the
member does not declare, each required field without a default is present
and not null, and each field present has its JSON kind at every list level
and in every map value, none of them null: an enum's value is one of its
values, a scalar's passes the scalar's validator (a UUID, a date, a
date-time), a nested object is one its type reads and an inner union one
some member reads. A field's own rules (a `min`, a `pattern`) take no part.

The naming file's
[`rust.tagged_union_decode`](/superschematic/reference/naming/#rusttagged_union_decode)
`= "tag"` changes this for a discriminated union: its `Deserialize` decodes
the member the discriminator names with the member's types, as the member
decodes on its own, so a scalar field is held to its Rust type alone (any
string for a `Network.Url`, any `i64` for a `Generic.Int64`). The
validators pick the same member and report its errors.

### Validate

The crate's `validators` module checks a JSON value against a type before
it is decoded, as the generated Go, TypeScript and Python validators do: a
missing required field, then a value of the wrong JSON type, then the
type's rules, with one error per failing value at its wire path
(`amountCents`, `tags[2]`, `labels.color`). `parse_<type>` fills the
type's `@default` values, refuses undeclared keys when you ask it to,
validates the value and decodes it:

```rust
use schemas_catalog_types::{validators, Money};
use superschematic_schema_runtime::{ParseError, UnknownFields};

fn read(value: serde_json::Value) -> Result<Money, ParseError> {
    let errors = validators::validate_money(&value);
    if !errors.is_empty() {
        // {"amountCents":[{"validator":"type","message":"expected a number"}]}
        eprintln!("{}", serde_json::to_string(&errors).unwrap());
    }
    validators::parse_money(value, UnknownFields::Refuse)
}
```

A `ParseError` says which step refused the value: `NotAnObject`,
`UnknownFields`, `Invalid` with the errors, or `Decode` with serde's.

`parse_<type>_bytes(bytes, UnknownFields::Refuse)` does the same from the
request's raw bytes. For a struct whose fields are scalars, enums, nested
structs, lists and maps of them, or discriminated unions, it reads the
JSON once, checking and decoding as it goes, with no `serde_json::Value`
built between (#887, #897); for any other type it parses the value first
and calls `parse_<type>`. It answers what `parse_<type>` answers for the
same bytes. A generated Rust server reads an eligible operation's body
this way.

A union whose members all have validators gets `validate_<union>`,
`prepare_<union>` and `parse_<union>`. `validate_<union>` picks the member
its `Deserialize` picks, by the discriminator or by shape, and validates
the value as that member, its defaults filled in, so the errors are at the
member's paths. A value that is not an object, or that no member reads,
validates: decoding refuses it. A type's validator checks each union field
with it, the member's errors nested under the field's path at each list
level and key (`payment.number`, `shapes[1].radius`), as the Go and
TypeScript validators report them.
`prepare_<type>` runs the same steps and returns the checked JSON value
instead of decoding it.
Each scalar the schema uses has `validators::scalars::validate_<scalar>`
and `validate_<scalar>_required`, and each enum `validate_<enum>`; they
take an `Option<&serde_json::Value>`. The scalar core's own checks come
from the `superscalar` crate (`scalar_rust_registry` names another
registry), and the Rust validators run the same vectors as the other
three languages in `internal/generator/parity`.

The naming file's [`[rust]`](/superschematic/reference/naming/#rust) table
adds two shapes to the types crate, for Rust code that another compiler's
output shaped: an associated constant per declared limit, such as
`Order::NOTES_MAX_LENGTH`, with the bounds of operation arguments in
`src/argument_limits.rs` (`limit_constants`), and `validate()` on each
struct and union, which checks the rules its fields declare with
`Validate<>` on the typed value and returns the broken ones by field path
(`validate_methods`). Both default to `off`, the crate this page
describes. Its `optional_json_null = "absent"` reads a null in an optional
single `Generic.JSON` field as `None` rather than `Some(Value::Null)`, so
the struct leaves the key out when it writes the document back. Its
`version_field = "off"` leaves the row's version (`_version`) out of the
struct of a versioned or optimistic table, so the struct neither writes
the key nor declares it; the repositories' row types keep it.

### Repositories

A DB schema's types crate also holds its tables' repositories, in
`src/orm.rs` (D116), behind its `postgres` feature, asynchronous over a
tokio-postgres client, and its `sqlite` feature, synchronous over a
`rusqlite` connection. They run the statements the Go ORM runs
([Database tables](/superschematic/guides/database-tables/#rust)). A Rust
server serves a `@tableOperation` from them
([The servers](/superschematic/guides/api-routes/#the-servers)), and the
acme-shop example's `shop-stock` reads and writes `shop-db` through them.

## Consume a generated SDK

An API schema with `outputs.sdk` for Rust writes `schemas-<name>-sdk`.
It needs `outputs.types` for Rust too: the SDK path-depends on the types
crate, and the build refuses the config without it. The struct is
`<Name>Sdk`:

```rust
use schemas_catalog_sdk::{CatalogSdk, ClientConfig};

let sdk = CatalogSdk::new(ClientConfig {
    base_url: "https://api.example.com".to_string(),
    auth_token: Some(token.to_string()),
    ..ClientConfig::default()
})?;
```

`ClientConfig::with_base_url(url, token, timeout_ms)` builds the same
config. `auth_token` is static. `auth_token_provider` /
`refresh_auth_token` cover per-request tokens and a one-shot refresh on 401. Each namespace is a
field of the SDK struct: `ProductQueries` and `ProductMutations` both live
on `sdk.product`, so a call is `sdk.product.get_product(id, None).await`.

`service_credential: Some(ServiceCredential::new(source))` is the calling
service's own credential
([D37](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d37-a-service-caller-beside-the-end-user-admitted-per-operation)):
`source(fresh)` returns it, and the SDK sends `Bearer <token>` in
`Service-Authorization`, or in each of `headers`, on every request. A 401
whose code is `service_unauthorized` calls `source(true)` once and retries,
without the end-user refresh. A server forwards its own caller per call
with `RequestOptions::forward(ctx.bearer_token())`: the call sends that
token as `Authorization`, or none for `None`, instead of the configured
one, and does not refresh it.

The SDK sends a call again after a 429, up to 3 times, as the Go SDK
does. It waits for the response's `Retry-After`, a number of seconds or
an HTTP date, and without one for 1 second, then 2, then 4, never longer
than 300 seconds; after the last send the 429 is the call's
`SDKError::Api`. `max_rate_limit_retries: Some(n)` in the config sets the
count, `sdk.with_max_rate_limit_retries(n)` gives an SDK with another
one, and 0 returns the first 429. These sends count apart from the one
end-user refresh and the one fresh service credential of a call.

The SDK keeps an idle connection for 30 seconds
(`client::POOL_IDLE_TIMEOUT`), where reqwest keeps one for 90, and for
half of the time a server states in the `Keep-Alive: timeout=N` header of
an HTTP/1 response once that is less. So it writes no request to a
connection the server is closing, which fails with "error sending
request". The time only goes down, every SDK made from one with a `with_`
method shares it, and `sdk.client().pool_idle_timeout()` reads it
([Idle connections](/superschematic/guides/client-sdks/#idle-connections)).

`<Name>Sdk::new_without_redirects(config)` builds an SDK that follows no
redirect, so a 3xx is the call's error, and
`sdk.with_json_response_observer(observer)` gives an SDK whose observer
sees the data of each successful JSON response before it is decoded.
`sdk.with_response_observer(observer)` gives one whose observer sees the
status and the headers of every response, an error's and each send's of a
call that is sent again among them, before the body is read. A
namespace's module names each operation's route in two constants,
`GET_PRODUCT_HTTP_METHOD` and `GET_PRODUCT_PATH_TEMPLATE`, the path as
the schema declares it with a `{name}` placeholder for each path
parameter, for a caller that sends the request itself through
`sdk.client().request_json(...)`. A POST, PUT or PATCH without a body
says `Content-Length: 0`, and an error whose body names no message gets
the Go SDK's for its status, `rate limit exceeded` for a 429.

A method returns `Vec<T>` for a list, `HashMap<String, T>` for a map
(`HashMap<String, Vec<T>>` for a map of lists) and `Option<T>` for a
`Nullable<T>`, `None` when the server answers null. A union decodes
through its own `Deserialize`, so an element it cannot read, or a null
one, is an error.

An operation without an input type takes its arguments as one input
struct, `<Operation>Input`, whose fields are sent under the arguments'
names as the schema spells them (`shadeByName`, not `shade_by_name`). On
`GET` they travel in the query string, and on every other method,
`DELETE` included, as the JSON body.

A map argument is a `HashMap<String, T>` field (`HashMap<String, Vec<T>>`
for a map of lists), as the route takes it, inside an `Option` when
optional, and is sent as a JSON object; `None` leaves it out. Before the
request, each value, and each element of a list value, is checked against
the route's own schema for it: the scalar's and the argument's rules, and
an object type's fields. Every failure is reported at once, at its path, in
one `SDKError::Config`:
`argument validation failed: linksByLocale[en][1]: invalid format; pointByName[a].x: must be at least 0`.

A union argument, alone or in a list, and a union field of an input are
validated before the request by the types crate's `validate_<union>`, as
the member the union holds. Every rule a member breaks is reported at
once, at its path, by the rule's name, in one `SDKError::Config`:
`input validation failed: payment.reference: minLength; shapes[1].radius: min`.

### Call a tool by its name

An MCP server written in Rust that serves an API's tools through the SDK,
in a process of its own, needs a typed call for each tool, which Rust
cannot make from `tools/schema.json` at run time. `mcpDispatch` on the
Rust SDK adds it to the crate, as `src/tool_dispatch.rs`:

```ts
sdk: { [TargetLanguage.Rust]: { enabled: true, mcpDispatch: true } }
```

```rust
use schemas_orders_api_sdk::tool_dispatch::{dispatch_tool, ToolAnswer};

let arguments = serde_json::json!({"id": id, "note": "gift"});
let answer = dispatch_tool(&sdk, "order.updateOrder", arguments.as_object().unwrap(), None).await?;
if let ToolAnswer::Json(order) = answer { /* the order, as JSON */ }
```

`dispatch_tool` takes a tool's name in `tools/schema.json`
(`order.updateOrder`, not its MCP handle) and its arguments as the tool's
`parameters` describe them, and sends each where the tool's method takes
it: the path, the query struct, the input, or `idempotencyKey` in the
call's options. The answer is the method's, encoded as JSON, or the
`BinaryStream` of an operation that streams. `DISPATCHED_TOOLS` lists the
tools it calls: every tool of the document, visible to MCP or not, so the
server decides which to publish. The build checks each tool's parameters
against its method's arguments and fails on a difference.

A list's filter argument
([Filters](/superschematic/guides/api-routes/#filters)) is read into the
method's typed filter, its `or` groups included: a member per field, a
value for equality or an object of operators (`in` and `notIn` a list, or
one value), as the API's own MCP endpoint takes it. The method then writes
and checks it as it does a filter a caller builds, so a filter the route
would refuse is the same `SDKError::Config`, before the request:

```rust
let arguments = serde_json::json!({"teamId": team, "filter": {
    "status": {"ne": "done"},
    "or": [{"assigneeId": me}, {"createdBy": me}]
}});
let issues = dispatch_tool(&sdk, "issues.listIssues", arguments.as_object().unwrap(), None).await?;
// filter[status][ne]=done&filter[or][0][assigneeId]=<me>&filter[or][1][createdBy]=<me>
```

A call's errors are a `ToolDispatchError`: `UnknownTool` for a name no tool
has; `Argument` for an argument the tool does not take or one that does
not decode into its Rust type, before any request; `Sdk` for the SDK's own
error; and `Unsupported` for a tool it names and cannot call, which is an
operation that uploads a file, one whose body is encrypted and one of a
scoped namespace. A filter that names a field or an operator its typed
filter does not have, or holds a value that does not decode into the
field's type, is an `Argument` whose `parameter` is the place in it, such
as `filter.or[1].createdBy`.

A Rust input type writes a field's default when a call leaves the field
out. The dispatch takes such a field out of the request body again, at
any depth, so the request holds what the caller sent and the server
applies its own default, as a call through the API's own MCP endpoint
does (`keep_sent_fields`).

An API that serves its own tools needs none of this: its router's MCP
endpoint runs each call through the operation's route
([An API's MCP endpoint](/superschematic/reference/mcp-tools/#an-apis-mcp-endpoint)).

## Serve a generated API

An API schema with `outputs.api` set to `language: "RUST"` writes the
axum server crate `schemas-<name>-api` under `schemas/dist/api/<name>`. It
needs `outputs.types` for Rust too: the crate depends on the types crate,
and the build refuses the config without it. `superschematic build
--api-language RUST` builds one service's server in Rust whatever its
config says; give it its own `--out`, so the two servers do not share an
output root. The acme-shop example's `rust-server` crate serves its
shop-orders service that way
([The Rust server](/superschematic/guides/api-routes/#the-rust-server)).
A [Topcoat](https://github.com/tokio-rs/topcoat) app can call the same
implementations from its pages, by each route's rules, through the crate
the Topcoat extension writes
([Pages with Topcoat](/superschematic/guides/topcoat/)).

`build_router` mounts every operation except those declared
`@manualRouteRegistration`, whose handler you write, for a response the
JSON envelope cannot hold, such as a file or a stream. Such an operation
has no method on its namespace's trait. The crate's `ManualRoutes` trait
has its handler instead, a method named by its namespace and operation
that takes the `RequestContext` the route builds and axum's `Request`,
and answers axum's `Response` or an `ApiError`:

```rust
#[async_trait]
impl ManualRoutes for Exports {
    async fn levels_export_level(&self, ctx: RequestContext, _request: Request) -> Result<Response, ApiError> {
        let sku = ctx.path_params.get("sku").cloned().unwrap_or_default();
        Response::builder()
            .header("content-type", "text/csv")
            .body(Body::from(format!("sku\n{sku}\n")))
            .map_err(|err| ApiError::internal(err.to_string()))
    }
}
```

`build_router_with_manual_routes(implementations, options, manual_routes)`
mounts each handler at its operation's route behind every step the route
would have as a mounted one: the request id, a webhook's verifier and its
controls, the caller the authenticator establishes included, which the
handler finds on `ctx.principal` (D51). Without it, `build_router`'s doc
lists each manual operation's method and path, and the service adds its
route to the router `build_router` returns:

```rust
let router = build_router(implementations)
    .route("/api/grid-imports", post(import_grid));
```

Each mounted operation is a method of its namespace's trait. It takes the
operation's arguments, decoded and checked, as one struct,
`<Namespace><Operation>Args`: a field per path, query and body argument,
typed as the schema declares it, and `input` for an input type. The method
returns the operation's result type. An operation without arguments has
no `args`, and one without a result returns `()`. A `@tableOperation` has
no method: the router serves it from the database's
[repositories](#repositories) (D116). One over a projection, which the
repositories do not read, stays such a method, and the build warns
([Operations the build serves](/superschematic/guides/api-routes/#the-servers)):

```rust
use schemas_catalog_api::{types, ProductGetProductArgs, ProductImplementation};
use superschematic_http_runtime::{ApiError, RequestContext};

#[async_trait]
impl ProductImplementation for Products {
    async fn get_product(&self, ctx: RequestContext, args: ProductGetProductArgs) -> Result<types::Product, ApiError> {
        self.store.find(args.id, args.include_archived).await.ok_or_else(|| ApiError::not_found("No such product"))
    }
}
```

An optional argument is an `Option`, a list a `Vec`, a list of lists a
`Vec<Vec<T>>` and a map a `HashMap<String, T>`. An optional
`Generic.JSON` body argument is an `Option<serde_json::Value>` that keeps
null apart from absent: `Some(Value::Null)` for a null. The crate
re-exports the types crate as `types`.

The router decodes each argument as the TypeScript server does. A path or
query value is read as its kind, a query list from repeated keys and comma
lists, and a body argument from its JSON value, each element checked at
its path (`labels[2]`, `grid[1][0]`, `shades[en]`). A UUID or timestamp is
checked by its scalar's validator, an enum against its values, and a
value against its scalar's and its own `Validate<>` rules. A value that
fails is a 400 problem whose `details` name it: `location` (`path`,
`query` or `body`), `parameter`, `path` inside a list or map, `reason`, and
`errors` with the rule it broke. An integer is an `i64`, as in the Go
server. A union argument, alone, in a list or in a map, is prepared by the
types crate's `prepare_<union>`, which validates the member the union
picks, and decoded by serde; a value that is not an object is `type`, and
one no member reads or whose member breaks a rule is refused as an object
argument is, "does not match the declared type".

An input is parsed by its type's `parse_<type>` with undeclared top-level
keys refused, as the Go and TypeScript servers refuse them. A body the type
refuses is a 400 problem, "Request body does not match the declared
input", whose `details.reason` says why and whose top-level `errors`
holds each field's errors by path, the member the Go server writes and
every SDK reads. A union field is validated as the member the union picks,
its errors under the field's path, and one no member reads is refused with
the reason "does not match the declared type", as the Go and TypeScript
servers refuse it:

```json
{"type": "about:blank", "title": "Bad Request", "status": 400, "code": "bad_request",
 "detail": "Request body does not match the declared input",
 "details": {"location": "body", "reason": "validation failed"},
 "errors": {"lines[0]": {"quantity": [{"validator": "min", "message": "must be at least 1"}]}}}
```

The naming file's [`[rust_api]`](/superschematic/reference/naming/#rust_api)
table changes how the Rust router reads an input body, for clients that
expect another router's answers: `undeclared_input_keys = "keep"` passes
an open input type's undeclared keys on to its decoder, which ignores
them. Its default is the answer above, and the Go and TypeScript routers
do not read it.

The router has no step that decrypts a body. The build refuses
an encrypted operation
([Encrypted payloads](/superschematic/guides/api-routes/#encrypted-payloads))
unless it is `@manualRouteRegistration`. The service's own handler for
such an operation receives the envelope as its body and decrypts it, as
the Go server's `PayloadDecryptor` does. The router has no multipart step
either, and answers JSON alone, so the build refuses an operation that
uploads files, or whose result is a `FileDownload`, unless it is
`@manualRouteRegistration`; the service's handler reads the multipart body
or answers the file. The Go and TypeScript servers serve both
([Files](/superschematic/guides/api-routes/#files)); support here follows.

An `@idempotent` operation's route keeps the key a request sends
([A call that runs once](/superschematic/guides/api-routes/#a-call-that-runs-once)),
after the permission check and around the timeout, as the Go and
TypeScript routers do (D140). `Implementations` gains
`idempotency_store`, an `Arc<dyn runtime::idempotency::Store>`, and the
crate states the table that keeps the keys as `IDEMPOTENCY_TABLE`. With
Deps, `Implementations::new` takes `db` and builds the store over it, the
runtime's `PostgresStore` or, on a SQLite file, its `SqliteStore`; a test
hands it a `MemoryStore`. On tokio the route runs its handler as a task of
its own, so a caller that goes away does not stop it before its answer is
kept. The Rust SDK's method of such an operation sends an
`Idempotency-Key` with each call
([An idempotency key](/superschematic/guides/client-sdks/#an-idempotency-key)).

An `@hmacVerified` operation's route
([Webhooks](/superschematic/guides/api-routes/#webhooks)) runs its
provider's verifier before the handler and its body extractor.
`Implementations` gains `webhook_verifiers`, a map from provider name to
an `Arc<dyn WebhookVerifier>`, and `build_router` panics without one for
every provider; `Implementations::validate_implementations` returns the
same message without panicking. `verify` is axum middleware: it answers a
request it refuses and passes one it accepts to `next`, rebuilt with the
body's bytes if it read them.

```rust
struct GitHubVerifier {
    secret: String,
}

#[async_trait]
impl WebhookVerifier for GitHubVerifier {
    async fn verify(&self, request: Request, next: Next) -> Response {
        let (parts, body) = request.into_parts();
        let Ok(bytes) = axum::body::to_bytes(body, 1 << 20).await else {
            return StatusCode::PAYLOAD_TOO_LARGE.into_response();
        };
        if !signature_matches(&self.secret, &parts.headers, &bytes) {
            return error_response(ApiError::unauthorized("The webhook signature does not match")).into_response();
        }
        next.run(Request::from_parts(parts, Body::from(bytes))).await
    }
}
```

For a provider that signs with a JWT carrying the body's SHA-256, such as
Plaid, the runtime's `JwtBodyHashVerifier` does the checking
([A JWT that carries the body's hash](/superschematic/guides/api-routes/#a-jwt-that-carries-the-bodys-hash)).
`WebhookVerifier` is the generated crate's trait, so wrap it in a type of
your own:

```rust
struct Plaid(JwtBodyHashVerifier);

#[async_trait]
impl WebhookVerifier for Plaid {
    async fn verify(&self, request: Request, next: Next) -> Response {
        self.0.verify(request, next).await
    }
}

let plaid = JwtBodyHashVerifier::new(JwtBodyHashOptions {
    header: "Plaid-Verification".into(),
    keys: WebhookKeys::Lookup(Arc::new(plaid_key)), // async fn(String) -> Result<Option<Value>, String>
    alg: JwsAlgorithm::Es256,
    max_age: Duration::from_secs(300),
    body_hash_claim: "request_body_sha256".into(),
    clock_skew: None,
    max_body_bytes: None,
})?;
```

`build_router_with_manual_routes` runs the verifier before a
`@manualRouteRegistration` webhook's handler. `build_router` does not
mount one, so wrap the route you add in `webhook_verified`:

```rust
let router = build_router(implementations)
    .route("/api/webhooks/github/raw", webhook_verified(post(receive_raw), github_verifier));
```

A route that needs a caller (`@auth`, `@requirePermission`,
`@requireOwnership` or an `Authenticated` set; see
[Auth and permissions](/superschematic/guides/auth-and-permissions/#what-a-route-requires))
asks `Implementations.authenticator` for one. The crate has that field
when an operation needs a caller, so a service that leaves it out does not
compile. An `Authenticator`, from `superschematic-http-runtime`, turns the
request's head into a `Principal` (its `subject`, `permissions` and
`claims`) or `None`:

```rust
struct Tokens {
    keys: KeySet,
}

#[async_trait]
impl Authenticator for Tokens {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(token) = bearer_token(&request.headers) else {
            return Ok(None);
        };
        Ok(self.keys.verify(token).map(|claims| Principal::new(claims.sub, claims.permissions)))
    }
}
```

The router answers 401 without a caller, and 403 when the caller holds
none of the route's permissions, by the nesting the Go and TypeScript
servers use. Override `permits` for a project with its own permission
vocabulary, such as a root permission, and have `has_own_matcher` answer
true: the behaviors' core then holds a caller to the permissions of the
API's catalog that `permits` grants, by name, as the Go and TypeScript
servers hold one to their matcher's (D103). A wrapper of an authenticator
answers what the one it wraps does. An `Err` from `authenticate`
answers with that error, for a failure that is not the caller's. The
handler puts the caller on `ctx.principal`, where an `@requireOwnership`
implementation checks that it owns the resource. With `auth_provider =
"oidc"`, the crate's `auth_provider` module builds one,
`OidcAuthenticator`, over tokens an OpenID Connect issuer signs, and with
`users = "login"` or `"directory"` the `IdentityAuthenticator` takes those tokens
([OpenID Connect sign-in](/superschematic/guides/oidc/)).

When an operation declares `@requireService` or `@allowService` (D37),
the crate also has `Implementations.service_authenticator`, an
`Arc<dyn ServiceAuthenticator>`. It reads the calling service from
`Service-Authorization`; `JwtServiceAuthenticator::new(config)` is the
standard one, over a `ServiceAuthConfig`, the JSON the Go and TypeScript
runtimes read too
([Service callers](/superschematic/guides/auth-and-permissions/#service-callers)).
Every route of such a crate runs the service step after the body limit
and before the end-user check, and the handler puts the caller on
`ctx.service_caller`. A stack's server that serves such an API and calls
it from another API it serves generates a loopback key at start,
`Loopback::generate`, whose token its client of that API sends to the
server's own loopback URL, and builds the authenticator over
`loopback.accept(callers)`, which admits the server itself.
A service listed by an `@allowService` operation stands in for the end
user, so there `ctx.principal` may be `None`. The refusals are 401
`service_unauthorized`, 403 `service_forbidden` and 503
`service_unavailable`. Without the `http-client` feature the
authenticator fetches no keys over the network: pass a `KeyFetcher`
with `with_key_fetcher`, or turn the feature on.

`@rateLimit`, `@bodyLimit` and `@timeout` apply as in the Go server. The
rate limit counts each client's requests to the operation per minute, in
process memory, and answers 429 with `Retry-After`. A stack's server
counts them in the API's `rateLimitStore` instead, when its config names
one (`RateLimits::with_store`, D75). A limit with `key: 'principal'`
counts per the caller the permission check admits, in
`Implementations.principal_rate_limit_store`, a store every replica shares
([A rate limit per principal](/superschematic/guides/api-routes/#a-rate-limit-per-principal)).
The limiter is the
operation's in a `RateLimits` registry, `RouterOptions::rate_limits`:
`build_router` makes a registry of its own, and routers built with one
registry share each operation's budget, as a Topcoat app's JSON API, its
procedures and its pages do. A client is the
`ClientIp` a layer of yours puts on the request, or else the peer address,
which axum records when the router is served with
`into_make_service_with_connect_info::<SocketAddr>()`. The router reads no
forwarding header: behind a proxy you trust, set `ClientIp` from that
proxy's header. Without either, every client of a route shares one bucket.
`@bodyLimit` answers 413 and replaces axum's default 2 MB limit on the
route's body; a route without it keeps axum's default. `@timeout` answers
504 and drops the handler's future.

A route's steps run in the Go server's order: the webhook verifier, the
rate limit, the body limit, the service step when the crate has one, the
permission check, then the timeout around the handler. Each refusal, and
each `ApiError` an implementation returns, is an RFC 9457 problem (`application/problem+json`) as the Go and
TypeScript servers write it: `type`, `title`, `status`, `detail` (the
error's message), `code` (`unauthorized`, `forbidden`,
`payload_too_large`, `too_many_requests`, `gateway_timeout`, or the
implementation's own), `requestId`, and `details` and `errors` when the
error has them (`ApiError::with_details`, `with_errors`).

Every response carries the request's id in `x-request-id`: the caller's
`X-Request-ID` when it is at most 128 characters without control
characters, else a fresh UUID. A success's `meta.requestId` and a
problem's `requestId` are the same id, and no response is cached
(`cache-control: no-store`). The router reads a body as JSON whatever its
`Content-Type`, an empty body as none (a 400 when the input or an argument
is required), and a body that is not JSON as a 400 problem.

`build_router_with_manual_routes` applies all of this to a
`@manualRouteRegistration` operation's route. `build_router` applies none
of it, since it does not mount one. Its doc lists each such operation's
controls. Apply them to the route you add with `RouteControls`, with a
clone of the authenticator:

```rust
let authenticator: Arc<dyn Authenticator> = Arc::new(Tokens { keys });
let router = build_router(Implementations {
    tenant: Arc::new(Tenants::new(pool)),
    authenticator: Arc::clone(&authenticator),
})
.route(
    "/api/tenant/custom-handler",
    RouteControls::new()
        .authorize(authenticator, &["tenants.admin"])
        .apply(post(custom_handler)),
);
```

The crate writes `openapi.json`, the document every server's build
writes, and `build_router` serves it at `GET /api/openapi.json` with a
[RapiDoc](https://rapidocweb.com/) page at `GET /api/docs`, as the Go
server does. The served document states version `1.0.0` and the server
`http://localhost:8080` unless you say otherwise. `build_router_with` takes
a `RouterOptions` to restate both, or to serve neither route:

```rust
let router = build_router_with(implementations, RouterOptions {
    openapi_version: env!("CARGO_PKG_VERSION").to_owned(),
    openapi_base_url: "https://api.example.com".to_owned(),
    ..RouterOptions::default()
});
```

The options also carry the rate limiters. A clone of a `RouterOptions`
shares its `rate_limits`, so two routers built from clones of one count a
client against one budget per operation, and `RateLimits::of(&operation)`
hands your own code the same limiter:

```rust
use schemas_catalog_api::operations::PRODUCT_GET_PRODUCT;
use schemas_catalog_api::runtime::RateLimits;

let limits = RateLimits::new();
let options = RouterOptions { rate_limits: limits.clone(), ..RouterOptions::default() };
let public = build_router_with(implementations.clone(), options.clone());
let internal = build_router_with(implementations, options);
// None for an operation without a @rateLimit.
let get_product = limits.of(&PRODUCT_GET_PRODUCT);
```

With `outputs.api.mcp` on, the options carry the MCP endpoint's too, as
`mcp`: its server info, its own rate limit and timeout, and the key and
the store of its confirmations
([A Rust API's endpoint](/superschematic/reference/mcp-tools/#a-rust-apis-endpoint)).

An API with a `@webhookEndpointOperations` set takes the service its routes
run through as `webhook_endpoints` (#821). A stack's server passes
`wired.webhook_endpoints()`, which the crate's wiring builds from the MCP
endpoint's event set. A server of your own passes the same. Without it, each
of those routes answers 500, and the log names the option.

A registry is meant for one app's operations. It keys each limiter by
the operation's method, path, namespace, name and rate, so two APIs'
operations of one name on different routes keep their own budgets; an
app that serves two APIs whose operations match on all of those gives
each API a registry of its own. Options compare their registry by
identity: a clone is equal to its original, and two
`RouterOptions::default()` are not equal.

The crate also exports `Api`, which answers a request with no transport
under it (D116;
[The Rust server](/superschematic/guides/api-routes/#the-rust-server)).
`Api::new(implementations)`, or `Api::with` and a
`RouterOptions`, builds it, and `api.handle(request).await` takes the
`http` crate's `Request<Bytes>`, its body already read, and answers a
`Response<Bytes>` through the handlers `build_router`'s routes run, the
MCP endpoint's among them. What needs a socket, a clock or a store shared
between requests stays the host's: the listener, TLS, the body's limit,
timeouts, rate limits, CORS and draining. `Api::UNROUTED` names the
`@manualRouteRegistration` operations it does not route. A host with no
async runtime drives `handle` with the runtime's `block_on`, which polls
on the calling thread: an API whose databases are SQLite files, and that
calls no other server, awaits nothing that needs a reactor.

The API crate's default `server` feature is the transport: `build_router`,
axum and tokio. A host that only calls `Api::handle` depends on the crate
with `default-features = false` (#589). `handle` then routes each request
itself, with no axum, tokio or tower in the build, and answers as the
router does.

A schema with an `@envVars` class (see
[Modeling types](/superschematic/guides/modeling-types/)) also gets the
crate's `config` module, whose `load_config()` reads the class's
variables from the environment and a `.env` file. It refuses a number
outside its range, and a `{:?}` of the config prints `[secret]` for each
`Secret<T>` field
([Secrets](/superschematic/guides/modeling-types/#secrets)). A schema
with no operations gets the same `src/config.rs` and no crate around it.
With [`rust.env_fragment_macros`](/superschematic/reference/naming/#rustenv_fragment_macros)
on, the module also exports a macro for each class the config extends or
composes, such as `config::impl_worker_env!`.

### The implementation crate

The crate's `config` module also holds `EnvConfig`, the API's
configuration: the `@envVars` settings, when it has them, and the fields
a [stack](/superschematic/guides/stacks/) sets for it (D57).
`load_env_config()` reads them through the HTTP runtime's `stackconfig`
readers, and its `ConfigError` names every variable missing or invalid,
one line each.

| Field | Type | For |
| --- | --- | --- |
| `<db>_database` | `stackconfig::Database` | the API's database, its `authDb` or its one DB dependency |
| `<api>_service` | `stackconfig::Service` | each API it `calls` |
| `<bucket>_bucket` | `stackconfig::Bucket` | each bucket it lists in `buckets` (D54): `<FIELD>_NAME` and `_ENDPOINT` on GCS, or `_PROVIDER`, `_PREFIX`, `_REGION`, `_PATH_STYLE`, `_ACCOUNT`, `_ROOT` or `_URL` on S3, Azure or a local directory ([On another provider](/superschematic/guides/buckets/#on-another-provider)) |
| `<store>_memory_store` | `Option<stackconfig::MemoryStore>` | each memory store it lists in `memoryStores` (D75); `None` when the field is unset, a disabled store |
| `<api>_callers` | `ServiceAuthConfig` | an API with `@requireService` or `@allowService`; `values-schema.json` lists its variables, which a deployment outside a stack sets |
| `<api>_cors` | `stackconfig::Cors` | every API: the origins of the sites that call it, none where no site does |
| `<api>_identity` | `identity::Config` | an API over the user model, parsed from `<API>_IDENTITY`'s JSON, the runtime's defaults when it is unset |

The crate's `deps` module declares what the implementation is built from,
and what it returns:

```rust
#[derive(Clone)]
pub struct Deps {
    pub config: EnvConfig,
    // runtime::postgres::Pool, for a database
    pub db: Pool,
    // a Rust SDK client per calls entry, here of shop-api
    pub shop_api: schemas_shop_api_sdk::ShopApiSdk,
    // runtime::bucket::Bucket per buckets entry, here of shop-media
    pub shop_media: Arc<dyn Bucket>,
    // runtime::memorystore::MemoryStore per memoryStores entry, here of shop-cache
    pub shop_cache: Arc<dyn MemoryStore>,
    pub span: tracing::Span,
}

#[derive(Clone)]
pub struct Handlers {
    pub product: Arc<dyn ProductImplementation>, // one per namespace
}
```

A field is left out when the API has nothing for it. `Handlers` also holds
the `authenticator` of an API whose operations need a caller and whose
`authDb` has no `User` table, and the `webhook_verifiers` of an API with
`@hmacVerified` operations: the implementation builds both.
`Implementations::new(handlers, ...)` joins the handlers with what the
server builds: the `Arc<IdentityAuthenticator>` of an API over the user
model, and the service authenticator of an API with a service clause,
each a typed argument, so none is forgotten. A callee needs
`outputs.sdk` for Rust, which the crate depends on by path. A bucket is
the runtime's provider-neutral `bucket::Bucket`, which puts, gets, heads,
deletes and lists objects and signs URLs for them, or, for a Bucket
service whose config says `contentAddressed`, the `bucket::ContentBucket`
over it, which names each object by the SHA-256 of its bytes
([Buckets](/superschematic/guides/buckets/)); the server, job or worker
opens it with the runtime's `bucket::open`, on GCS, or on the emulator
`stack dev` runs, with the runtime's `gcs` feature, which the entrypoint's
crate turns on and the API crate does not. On S3, Azure Blob Storage or a
local directory, which `<FIELD>_PROVIDER` names, it opens it with the
runtime's `bucket-s3`, `bucket-azure` or `bucket-local` feature, off by
default: the entrypoint's crate forwards them, and `bucket-all`, as
features of its own, for `cargo build --features bucket-all`. A memory store is the runtime's `memorystore::MemoryStore`,
whose channels and keys the store's definitions crate builds
([Memory stores](/superschematic/guides/memory-stores/)); the entrypoint
opens it on Redis or Valkey with the runtime's `memorystore-redis`
feature, which only an entrypoint whose APIs list a store turns on, or
disabled when its field is unset. The crate turns on the
runtime's `postgres` feature for a
database, `identity-postgres` beside the user model, so the identity
store runs over `Deps.db` (`runtime::identity::PostgresPool`), and
`http-client` for a callee. For a database whose DB service lists
`sqlite` first it turns on `sqlite` and, beside the user model,
`identity-sqlite`: the crate's `identity::store_on_file(&db)` builds the
store on a connection of its own to the SQLite file `Deps.db` holds
(D116).

The implementation is a crate of its own at the naming file's
[`[implementation_paths]`](/superschematic/reference/naming/#implementation_pathsrust)
`rust` template, `rust/<service>` from the parent of the schemas root by
default. `build --scaffold` and `build-all --scaffold` write a missing one
for each Rust API built: a `Cargo.toml` (`schemas-<service>-implementation`)
that depends on the API crate and the runtime by path, and a `src/lib.rs`
whose methods answer 501. It never writes into a directory that holds a
`Cargo.toml`.

```rust
pub async fn create(deps: Deps) -> Result<Handlers, Box<dyn std::error::Error + Send + Sync>> {
    let deps = Arc::new(deps);
    Ok(Handlers {
        product: Arc::new(Products { deps: Arc::clone(&deps) }),
    })
}
```

A server builds the router from it:

```rust
let handlers = schemas_catalog_implementation::create(deps).await?;
let router = build_router(Implementations::new(handlers, authenticator, service_authenticator));
```

For an API with a `@manualRouteRegistration` operation, the scaffold also
writes `create_manual_routes`, whose `ManualRoutes` has a handler per
such operation that answers 501, and a dependency on axum, whose
`Request` and `Response` the handlers take and answer:

```rust
pub async fn create_manual_routes(
    deps: Deps,
) -> Result<Arc<dyn ManualRoutes>, Box<dyn std::error::Error + Send + Sync>> {
    Ok(Arc::new(ShopStockManualRoutes { deps: Arc::new(deps) }))
}
```

With `scaffoldsOutputDir` set, the build writes starter implementations
once, never overwriting them: a `mod.rs` with one module per namespace,
and in each namespace's directory a `mod.rs`, `implementation.rs` with the
`Implementation` struct and its one impl of the namespace trait, and a
file per operation with the function that impl calls, typed as the trait
method is. Mount the directory
as a module of the service's crate and build `Implementations` from it:

```rust
#[path = "implementations/mod.rs"]
mod implementations;

let router = build_router(Implementations {
    tenant: Arc::new(implementations::tenant::Implementation::new()),
    authenticator: Arc::clone(&authenticator),
});
```

An operation added to the schema later is a method the scaffold's impl
lacks; the compiler names it, and you add it with its file.

### Rust servers

In a [stack](/superschematic/guides/stacks/#rust-servers), a server that
serves Rust APIs needs no `main` of yours: the stack's build writes its
crate, `schemas/dist/server/<stack>/<server>/`, whose `src/main.rs`
loads each API's `EnvConfig`, opens a Postgres pool per database and each
bucket its APIs list, builds each `Deps` with its SDK clients and buckets
and calls the implementation's `create`, and its `create_manual_routes`
for an API with a `@manualRouteRegistration` operation, builds the
identity and service authenticators and passes them to
`Implementations::new`, mounts the manual routes' handlers with
`build_router_with_manual_routes`, and serves the routers with
`/healthz`, `/readyz`, JSON logs and a drain on SIGTERM. A stack's build
refuses an implementation that declares no `create_manual_routes` while
its API declares a manual route, and says what to add. One whose
`Cargo.toml` lacks a dependency its scaffold would write now, as axum
after the API gains a manual route, or a memory store's definitions after
it lists one, draws a warning that names the entry to add (D100):

```
warning: stack shop-stack: the implementation of shop-stock, at rust/shop-stock, does not depend on axum, which its scaffold depends on now; the build wrote the crate's Cargo.toml once and does not write it again, so add

    axum = "0.8.9"

to its [dependencies] (D100)
```

The build scaffolds a
missing implementation crate at the `rust` template, and the server's
`Cargo.toml` depends on it by the package name its `Cargo.toml` gives it,
so you may rename it. Each build of the stack copies the crate into the
output root, `schemas/dist/impl/<service>/`, with its path dependencies
re-based there and the API crate's naming that output root's, and the
server builds against the copy, so any output root builds against its
own API crates; edit the crate, which the next build copies again.

The server crates are the members of the Cargo workspace whose root is
`schemas/dist/Cargo.toml`; the generated crates and the implementations'
copies are path dependencies. Commit `schemas/dist/Cargo.lock`, which each
build of the stack brings up to date with `cargo update --workspace`:
`stack dev`, the image and the generated CI build with `--locked` from
it. The naming file's `[paths]` `http_runtime_rust`, `schema_runtime_rust`
and `scalar_rust` name the checkouts the crates depend on, and the image
builds from a context that holds them.

On the `embedded` target, an environment's Rust servers and workers run
as one binary, each database a SQLite file that the binary migrates as it
starts, from the plans `stack build --release` records
([Build one binary](/superschematic/guides/stacks/#build-one-binary)).

The platform features of D152 to D159, runtime providers, references and
attachments, recurrence and the calendar, search across tables,
notifications, outside parties and agent runs, were built in TypeScript
first. The Rust runtime, the repositories and the generated server now
serve them too, on Postgres and on a SQLite file, and the generated server
builds them into its `Deps`; the table at the top of each guide says what
is left in Rust
([Runtime providers](/superschematic/guides/runtime-providers/),
[Notifications](/superschematic/guides/notifications/),
[Outside parties](/superschematic/guides/parties/),
[Agent runs](/superschematic/guides/agent-runs/)).

### Jobs and workers

An API's `@job` and `@worker` classes (D52, D53, D65) add two traits to
its crate's `deps` module, a method per class in snake case:

```rust
#[async_trait]
pub trait Jobs: Send + Sync {
    async fn order_restocks(&self, shutdown: Shutdown) -> Result<(), BoxError>;
}

#[async_trait]
pub trait Workers: Send + Sync {
    async fn reorder_stock(&self, message: schemas_shop_db_types::StockLow) -> Result<(), BoxError>;
}
```

`Shutdown` and `BoxError` are the HTTP runtime's. A job's run fails when
its method returns an error; SIGTERM cancels `shutdown`. A worker's
message is done when its method returns `Ok`, and an error or a panic
fails it, to be retried after the queue's backoff. When the worker stops
and its grace is over, a method still running is dropped and its message
given back, so a method must be safe to run twice for one message.

The message is a type of the database's Rust types, which the database
must generate (`outputs.types` for Rust), and which the API crate
re-exports as `database_types`. Their `queues` module holds each queue's
descriptor as JSON, `STOCK_LOW_QUEUE`, which the runtime's
`queue::QueueDefinition::parse` reads: an implementation enqueues with it
in the transaction whose writes caused the message (`queue::enqueue`),
and a worker claims with it. A location crosses as a `POINT` and a
duration as an `INTERVAL` of its whole microseconds, as Go and TypeScript
write them ([Queues](/superschematic/guides/queues/)). A queue whose
message holds a list of either, a `POINT[]` or `INTERVAL[]` column, is
left out, saying why, and the build refuses a Rust worker of it.

The scaffold writes `create_jobs` and `create_workers` beside `create`,
each method failing until you implement it:

```rust
pub async fn create_jobs(deps: Deps) -> Result<Arc<dyn Jobs>, BoxError> {
    Ok(Arc::new(ShopStockJobs { deps: Arc::new(deps) }))
}
```

An implementation crate is written once, so one that predates its API's
jobs or workers lacks them. The stack's build reads its `src/lib.rs` and
refuses it, naming the function to add and its methods.

A `@behaviorWorker` of a table (D103) is a worker too, and needs no
method: its crate runs the table's deadline, change and event queues
through the handlers the API crate's behaviors module holds. It builds
`Deps` and calls `create_workers` only when the table's behaviors emit
events, each of which it hands to a method of `Workers` that you write
([A table's deadlines](/superschematic/guides/api-routes/#a-tables-deadlines-timers-and-its-worker),
[A behavior worker's event handlers](/superschematic/guides/queues/#a-behavior-workers-event-handlers)).

In a stack, each job and each worker gets a crate of its own beside the
server's, `schemas/dist/server/<stack>/<job>/`, a member of the same
workspace, named `schemas-<stack>-<job>-job` or `-worker`, whose binary is
the deployable's name. Its `src/main.rs` loads the API's `EnvConfig`,
opens the pool, the SDK clients and the buckets, builds `Deps` and calls your
`create_jobs` or `create_workers`. A job then runs its method once with
`Shutdown::on_signals()`, logs `job started` and `job done` or `job
failed`, and exits 1 on a failure; a worker runs the runtime's
`worker::run_worker` over a `queue::PostgresQueue` of its queue's
descriptor, with `WORKER_CONCURRENCY` or the decorator's concurrency and
its grace. Over a database whose DB service lists `sqlite` first (D116),
`Deps.db` is the database's SQLite file, which a job and a worker open as
the server does, and a worker runs `worker::run_drain` over a
`worker::SqliteWorker` of its queue, on a connection of its own per
message it handles at a time
([Queues on SQLite](/superschematic/guides/queues/#on-sqlite)). Neither
serves a port or builds an identity service or a
router, so a stack gives neither the callers, identity or CORS field. For
an API with a callers field, the crate's config module adds
`load_background_env_config()`, which the job's and the worker's
`main.rs` call: it loads what `load_env_config()` does, but leaves the
callers field without issuers. The identity config and CORS fields read
as their defaults when unset. Their log lines name the deployable as
`"job"` or `"worker"`, where a server's name it `"server"`. Each
entrypoint installs its log with `telemetry::start`, the runtime's `otel`
feature, which exports the deployable's traces when the environment names
an OTLP collector ([Traces](/superschematic/guides/traces/)).

### Users and sessions

When the API's `authDb` has a `User` table, the core user model (D50),
and an operation needs a caller, the crate authenticates with the identity
runtime, the `identity` feature of `superschematic-http-runtime`.
`Implementations.authenticator` is then an `Arc<IdentityAuthenticator>`
rather than any `Authenticator`, so a service that leaves it out, or
passes another, does not compile. A caller is the user whose session the
request carries, as a bearer token or the session cookie, with the
permissions of their roles. `build_router` mounts the runtime's handler of
each `@userSessions` and `@userAdministration` route, behind its rate
limit and its caller, and answers the CORS of the identity config's
`trustedOrigins`. The implementation has no method for those routes.

The crate's `identity` module holds the authDb's descriptor and builds
the store and the service over it:

```rust
use schemas_catalog_api::runtime::identity::{Config, IdentityAuthenticator, TokioPostgres};
use schemas_catalog_api::{build_router, identity, Implementations};

let store = identity::store(TokioPostgres::new(client))?;
let service = Arc::new(identity::service(Arc::new(store), Config::parse(&config_json)?)?);
let router = build_router(Implementations {
    product: Arc::new(Products::new(pool)),
    authenticator: Arc::new(IdentityAuthenticator::new(service)),
});
```

The store's SQL client is the service's choice, through the crate's
features: `identity-postgres` adds `TokioPostgres`, `identity-sqlite`
adds `Rusqlite`, and with neither the service binds a `Client` of its
own. The crate a build writes turns `identity-postgres` on itself, since
its `authDb` is its database, so `PostgresPool` runs the store over
`Deps.db` ([The implementation crate](#the-implementation-crate)).

```toml
schemas-catalog-api = { path = "schemas/dist/api/catalog", features = ["identity-postgres"] }
```

The acme-shop example's Rust server builds both over SQLite, with
`identity-sqlite`
([The Rust server](/superschematic/guides/api-routes/#the-rust-server)).

`identity::service` hands `capabilities` the route table of every
operation (`identity::routes`, keyed by OpenAPI operation id) and the
administration routes' permission prefix; set a clock or another
permission rule with `with_clock` or `with_permits` before you share it.
A password hash runs on tokio's blocking pool, so serve the router on a
tokio runtime. The generated Rust SDK signs in with a bearer session:
`login` answers the token, which `set_token` sends on every later call.

### Calling an operation in-process

A Rust caller in the same process, such as a server-rendered page or a job,
can call an implementation directly, by the route's rules. Each operation
has an `OperationInfo` in the crate's `operations` module (its route,
whether it needs a caller, its permissions), and each `Args` struct has
`check()`, which refuses what the router would refuse, with the same 400:

```rust
use schemas_catalog_api::operations::PRODUCT_GET_PRODUCT;

let caller = PRODUCT_GET_PRODUCT.admit(implementations.authenticator.as_ref(), caller)?;
args.check()?;
let product = implementations
    .product
    .get_product(PRODUCT_GET_PRODUCT.context(caller), args)
    .await?;
```

`admit` answers 401 without a caller for an operation that needs one, and
403 when the `Authenticator`'s `permits` refuses its permissions; for an
operation that needs none it hands the implementation none, as the route
does. `ApiError` implements `std::error::Error`, so `?` carries a refusal
into the caller's own error type. The crate re-exports the runtime as
`runtime`.

`admit` is a call that names no service caller (D37). It runs the
route's service step first, so a `@requireService` operation refuses it,
with or without a user clause, as its route refuses a request without a
service credential: 401 `service_unauthorized`. An `@allowService`
operation, and one without a service clause, admit as before. To call a
`@requireService` operation, name the service the process acts for with
`ServiceCaller::in_process`, and admit it as the route admits a service:

```rust
use schemas_stock_api::operations::STOCK_RESERVE_STOCK;
use schemas_stock_api::runtime::ServiceCaller;

let service = ServiceCaller::in_process("shop-app", ["shop-orders"]);
let caller = if STOCK_RESERVE_STOCK.admit_service(Some(&service))? {
    None
} else {
    STOCK_RESERVE_STOCK.admit_end_user(implementations.authenticator.as_ref(), caller)?
};
args.check()?;
let reservation = implementations
    .stock
    .reserve_stock(STOCK_RESERVE_STOCK.service_context(service, caller), args)
    .await?;
```

`admit_service` applies the rule the router applies. It answers 403
`service_forbidden` when the operation's `from` lists none of the APIs the
caller serves. It answers `true` when the caller alone is admitted, a
listed caller of an `@allowService` operation, which then needs no end
user. It answers `false` when the end-user step still applies:
`admit_end_user` checks the end user the service acts for, as the route
checks the one a service forwards. `service_context` hands the
implementation the caller in `ctx.service_caller`, as the route does. The
caller presents no credential, so its `subject` is empty: within one
process, the rule makes such a call deliberate rather than proving who
makes it. A Topcoat app calls these operations through
`operations::as_service(&caller)`
([Topcoat](/superschematic/guides/topcoat/)).
