---
title: Python
description: Install the CLI, write a schema, build it, and consume generated Python types and the Python SDK.
sidebar:
  order: 3
---

Generated Python types are a Pydantic v2 package. The Python SDK is a sync
HTTP client over those types. Module names come from
`python_types_module_prefix` and `python_sdk_module_prefix` /
`python_sdk_module_suffix` in
[superschematic.toml](/superschematic/reference/naming/).

## Requirements

- Python 3.12 or newer, which CI tests on (`PYTHON_VERSION` in
  `tools.env`): the generated types and SDK packages declare
  `requires-python = ">=3.12"`. The schema runtime itself takes 3.9 or
  newer.
- The [CLI](/superschematic/install/go/).
- The generated types package needs Pydantic 2.12 or newer. Scalars come
  from the `superscalar` wheel, unpublished until superscalar's first
  release; until then the schema runtime and generated packages resolve it
  from a checkout.

A types package whose schema declares a
[version graph](/superschematic/reference/version-graphs/#use-the-engine-from-python)
depends on `superschematic-versiongraph`, the engine and its Postgres and
SQLite adapters, also unpublished: it is a PyO3 extension that uv builds
from a checkout with maturin, which needs cargo.
`[paths].versiongraph_python` points the generated `pyproject.toml` at
`runtime/versiongraph/python` through `[tool.uv.sources]`. Its Postgres
client binds psycopg 3, the package's `postgres` extra
(`superschematic-versiongraph[postgres]`); its SQLite client binds the
standard library's `sqlite3` and needs no extra
([The engine and its adapters](/superschematic/reference/version-graphs/#the-engine-and-its-adapters)).

## Install

The CLI install is on the [Go](/superschematic/install/go/) page. Author
schemas in TypeScript, JSON or YAML; you do not need a Python authoring
package.

From `v0.1.0-alpha.1`, generated packages install like any other
distribution once you publish them. The schema runtime the generated code
imports is `superschematic-schema-runtime`:

```
pip install superschematic-schema-runtime
```

Pre-releases use the PEP 440 spelling (`0.1.0a1`). `pip` skips them unless
you pass `--pre`.

## Write a schema

`schemas/services/catalog/schema.config.ts`:

```ts
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "catalog",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Python]: { enabled: true }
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

Python types land under `schemas/dist/types/python/catalog` as the module
`schemas_types_catalog` (default prefix `schemas_types_`, stem `catalog`).
Add that directory to the environment you run, or install the generated
package with `uv pip install` / `pip install` from the path.

## Consume generated types

```python
from schemas_types_catalog import Money

money = Money.from_json('{"amountCents": 199, "currency": "USD"}')
print(money.amount_cents, money.currency)

errors = money.validate_all()
if errors:
    print(errors.to_dict())

payload = money.to_json()
```

`from_json` / `from_dict` are strict. `from_json_non_strict` /
`from_dict_non_strict` are not. YAML variants exist when the package
depends on PyYAML. Field names in Python are snake_case; JSON keys stay
as the schema spelled them. `validate_all()` checks the model's fields
and every model they hold, in lists and maps too, each nested error
under its path (`lines[0].quantity`). It keys its errors by the
snake_case names; `validate_all(by_alias=True)` keys them by the JSON
names, nested fields included, as the Go and TypeScript validators do.
`str()` of the result lists each error. A `pattern` rule holds the
pattern rewritten so `re` matches what Go's RE2 matches: `\d`, `\w`, `\s`
and `\b` are ASCII classes and `$` is the end of the text, as every other
language's validators read them.

A model's field that holds a union is read as the member the types
package's `unions.pick_union_member` picks, the structural predicate every
language picks by, before pydantic validates it. With
[`python.tagged_union_decode`](/superschematic/reference/naming/#pythontagged_union_decode)
set to `"tag"`, a field of a discriminated union is left to pydantic,
which takes the member the discriminator names and validates it under the
caller's `strict`, `extra` and `context`.

The model of a `@versioned` or `@optimistic` table holds the row version,
`version_` by the wire name `_version`. With
[`python.version_field`](/superschematic/reference/naming/#pythonversion_field)
set to `"off"`, it holds none, and a payload's `_version` is dropped as an
undeclared key.

Four more `[python]` keys shape what a project's Python code reads:
[`python.finite_bounded_numbers`](/superschematic/reference/naming/#pythonfinite_bounded_numbers)
refuses NaN and infinity in a bounded number,
[`python.required_json_null`](/superschematic/reference/naming/#pythonrequired_json_null)
reads `None` in a required `Generic.JSON` field as JSON null,
[`python.sdk_response_errors`](/superschematic/reference/naming/#pythonsdk_response_errors)
makes the SDK raise a response reader's own error, and
[`python.json_scalar_parse`](/superschematic/reference/naming/#pythonjson_scalar_parse)
keeps a JSON object scalar that declares no parse as it is, its keys in
their order.

## Load environment variables

A schema with an `@envVars` class gets its loader in the types package,
as the module `<module>.config`, even when the class is all the schema
declares:

```python
from schemas_types_shop_config.config import EnvConfigError, load_shop_config

config = load_shop_config()   # reads os.environ; pass a mapping in tests
config.PORT                   # an int; the schema default when unset
config.API_KEY.reveal()       # a Secret<string> field is a SecretValue
repr(config)                  # ... API_KEY=[secret] ...
```

`load_<type>` is the `@envVars` class's name in snake_case, and it returns
`Loaded<Type>`, a frozen dataclass with one attribute per variable, named
as the variable is. It checks each variable's text by its schema type, as
the TypeScript loader does: a `number` is an integer, a float scalar a
finite number, a boolean `true` or `false`, and an enum one of its values,
which it returns as the package's enum member. It then reads the values
through the package's own model, so a scalar runs its validators and a
number its range, and `validate_all` checks the field's `Validate` rules.
An unset or empty variable takes the schema default, else `None`. The
loader raises `EnvConfigError`, a `ValueError`, naming every missing or
invalid variable in `problems` and never its value. A `Secret<T>` field
prints as `[secret]` in `repr`, `str`, a format and a log line, everywhere
except `reveal()`, and a config that holds one cannot be pickled. The
loader reads no `.env` file. A `Runtime<T>` field is read once, as any
other: the Python loader writes no Live handle.

## Consume a generated SDK

An API schema with `outputs.sdk` for Python writes
`schemas_<stem>_sdk` (default prefix `schemas_`, suffix `_sdk`). It needs
`outputs.types` for Python too: the SDK validates inputs with the types
package, and the build refuses the config without it.

```python
from schemas_catalog_sdk import CatalogSDK, ClientConfig

sdk = CatalogSDK(ClientConfig(
    base_url="https://api.example.com",
    auth_token=token,
))
product = sdk.product.get_product(id)
```

`auth_token` is static. `auth_token_provider` is called per request.
`set_token` / `clear_token` change the token after construction.
Each namespace is a snake_case property of the SDK: `ProductQueries` and
`ProductMutations` both live on `sdk.product`.

`service_credential=ServiceCredential(token=..., headers=...)` is the
calling service's own credential
([D37](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d37-a-service-caller-beside-the-end-user-admitted-per-operation)):
`token(fresh)` returns it, and the SDK sends `Bearer <token>` in
`Service-Authorization`, or in each of `headers`, on every request. A 401
whose code is `service_unauthorized` calls `token(True)` once and retries,
without the end-user refresh. The Python SDK has no option to forward an
end user, since no server is written in Python.

`client=ClientIdentity(name=..., version=...)` names the app the SDK runs
in, which it sends as `X-Client-Version`
([The client's name and version](/superschematic/guides/client-sdks/#the-clients-name-and-version)).
A method of an `@idempotent` operation sends an `Idempotency-Key`, its
`idempotency_key` argument or a fresh UUID
([An idempotency key](/superschematic/guides/client-sdks/#an-idempotency-key)).

With the types package installed, an input is checked before the request:
pydantic checks its types and required fields, then `validate_all` checks
the schema's rules (`listMin`, `minLength`, `min`, `pattern`, ...) on the
input and on every object it holds. A failure raises `ValidationError`,
whose `errors` maps each path (`lines`, `lines[0].quantity`) to its rule
and message, as the Go and TypeScript SDKs report them. A union field's
member is checked the same way, at `payment.number`. A union argument is
read as the member the union picks, as a union response is read, and its
member's rules checked, at `shape.radius`; one no member reads raises
`ValidationError` before the request.

A response outside 2xx raises `APIError`, whose message is the problem's
`detail` and which carries the `status_code`, the problem's `code` and the
`request_id` (the problem's `requestId`, else the `X-Request-ID` header).
`AuthenticationError` (401), `AuthorizationError` (403) and
`RateLimitError` (429, with `retry_after`) are subclasses of it. The SDK
retries a 429 up to 3 times after `Retry-After`
(`max_rate_limit_retries`). A call that takes longer than its
[timeout](/superschematic/guides/client-sdks/#how-long-a-call-may-take)
raises `RequestTimeoutError`.

A method returns `list[T]` for a list, `dict[str, T]` for a map
(`dict[str, list[T]]` for a map of lists) and `T | None` for a
`Nullable<T>`, which is `None` when the server answers null.

With the types package installed, a response is read as its type, at each
list level, in each value of a map and in each item of a page. A model is
read with `from_dict_non_strict`. A union is read as the member its alias
picks: by the discriminator when every member marks the same field
`@internalMetadata`, and otherwise the member the payload fits best, by
pydantic's smart union matching. An enum stays the string the API sent.
A union field of a model, and a union argument, are read as the member
the types package's `unions.pick_union_member` picks, the structural
predicate every language picks by (see the Go, TypeScript and Rust
pages), so nothing is coerced: `{"radius": "1"}` is no circle. Under
`python.tagged_union_decode = "tag"`, a discriminated union is read as the
member its discriminator names, by the member's `model_validate`.
A value its type cannot read, or data that is not the list or map the
operation returns, raises `SDKError` naming where it is in the response
(`data[1]`, `data[a]` for a map's key `a`, `data.items[0]`), with
pydantic's error as its cause.

An operation without an input type sends its arguments where the route
reads them: on a `GET` in the query string, and on any other method, a
`DELETE` among them, as the fields of the JSON body. A `QueryParam<T>`
argument is always in the query string.

An object-type argument of an operation that is not a `GET`, in a list, a
list of lists or a map, is checked the same way, with each failure under
the argument's path (`points[0].x`, `grid[0][1].pinLabel`,
`point_by_name[a].x`). It is sent as
pydantic read it, by wire name, so a value pydantic coerces, such as the
text `"1"` for a number, reaches the route as the number. Each value of an
argument is checked at its own path, and `None` there, as a required
argument or a list element of any type, is `required` (`related[1]`).

A `Generic.JSON` argument of an operation that is not a `GET` is typed as
the types package's `GenericJSON`, the type of a `Generic.JSON` field, and
is sent as the JSON value it holds: a `dict`, a `list`, a `str`, a
number or a `bool`. `None` for a required one or a list element raises
`ValidationError`, and so, with the types package installed, does a value
JSON cannot hold (`NaN`, a `set`, a key that is not a string). In the
query string, a `GET` argument or a `QueryParam<T>`, a `Generic.JSON`
stays a `str`.

A `Generic.StringMap` or `Embedding.Vector` argument of an operation that
is not a `GET` is typed as the types package's `GenericStringMap` or
`EmbeddingVector`, the type of a field of it, and is sent as the JSON
object or array it holds. With the types package installed, JSON text such
as `'{"region": "eu"}'` is read into that object or array, as the types
package reads a field, and a value of another shape raises
`ValidationError` at the argument. `None` for a required one or a list
element raises `ValidationError`. In the query string each stays a `str`.

A map argument is typed `dict[str, T]` (`dict[str, list[T]]` for a map of
lists), as the route takes it, and is sent as a JSON object of its values
as validated; an optional one is left out when it is `None`. Before the
request, `None` for a required map is `required`, a key that is not a
`str` fails the argument, `None` as a value or a list element is
`required` at `name[key]` or `name[key][i]`, and with the types package
installed each value or list element is validated as `T` there, a failure
inside an object at `name[key].field`. Every failure is raised at once.

An operation that returns a `Generic.JSON`, `Generic.StringMap` or
`Embedding.Vector` is typed as returning the same alias, and returns the
JSON value as decoded.

An optional argument left as `None` is not sent, but for an optional
`Generic.JSON`, whose null is a value: its default is the SDK's `UNSET`,
so leaving it out sends nothing and passing `None` sends `null`. An input
type's optional `Generic.JSON` field is sent as `null` when the model was
given `None` for it, and left out when it was not
([null in an optional Generic.JSON](/superschematic/reference/json-scalars/#null-in-an-optional-genericjson)),
and so is a member of an update whose null clears its column
([Null and a member left out](/superschematic/guides/client-sdks/#null-and-a-member-left-out)).
