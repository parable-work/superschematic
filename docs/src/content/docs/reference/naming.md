---
title: Naming file
description: Every key of superschematic.toml and its default.
sidebar:
  order: 1
---

`superschematic.toml` sits at the schemas root (the parent of `services/`).
`build`, `build-all` and `migrate plan` load it from there, or from
`--naming`; `migrate plan` loads the previous version's from that
version's own schemas root when it has one. `format` walks up from the
file you pass and loads the first one it finds, unless you pass
`--naming`.
`json-schema`, `behaviors` and `catalog` have no service directory; they
use the built-in defaults unless you pass `--naming`.

A missing file is `Default()`. A key left out keeps its default. An
unknown top-level key is an error, except keys under `[extension.<name>]`,
which the named extension validates.

The file at the repository root is the defaults written out so a
deployment can copy it. Structural suffixes (`-types`, `-sdk`, `-api`, the
`types/go` and `sdk/go` subpaths) are not configurable; they describe the
artifact kind.

## Top-level keys

### `go_module_root`

Default: `example.com/schemas`

Prefix of every generated Go module path:
`<root>/types/go/<name>`, `<root>/orm/<name>`, `<root>/api/<name>`,
`<root>/sdk/go/<name>`.

It, and every other `*_go_module` key, is a Go module path:
slash-separated elements of letters, digits, `.`, `_`, `~` and `-`. The
file is refused with any other value.

### `npm_scope`

Default: `@schemas`

npm scope of generated TypeScript packages and of the service authoring
packages schemas import from each other: `<scope>/<name>-types`,
`<scope>/<name>-sdk`, `<scope>/<name>-api` (a TypeScript API server),
`<scope>/<name>`.

### `python_types_module_prefix`

Default: `schemas_types_`

Prefix of generated Python type modules: `<prefix><stem>`, where stem is
the schema name with `-` folded to `_`.

### `python_sdk_module_prefix`

Default: `schemas_`

Prefix of generated Python SDK modules. Combined with
`python_sdk_module_suffix`: `<prefix><stem><suffix>`.

### `python_sdk_module_suffix`

Default: `_sdk`

Suffix of generated Python SDK modules.

### `rust_crate_prefix`

Default: `schemas-`

Prefix of generated crates: `<prefix><name>-types`, `<prefix><name>-sdk`,
`<prefix><name>-api`, and `<prefix><name>-rules`, the project's rules
crate of a DB schema whose tables compose a behavior the core's crate
does not ship (D103).

### `scalar_go_module`

Default: `github.com/parable-work/superscalar/go`

Go module path of the scalar library generated Go code imports.

### `scalar_npm_package`

Default: `superscalar`

npm package of the scalar library. Always added to `authoring_packages`
if you omit it there.

### `scalar_pypi_dist`

Default: `superscalar`

PyPI distribution name of the scalar library.

### `scalar_python_module`

Default: `superscalar`

Python import name of the scalar library.

### `scalar_rust_crate`

Default: `superscalar`

Cargo crate name of the scalar library. Generated Rust spells it with
`-` folded to `_`.

### `scalar_rust_registry`

Default: unset, which reads the scalar crate's builtin registry,
`<scalar_rust_crate>::Registry::builtin()` with the crate name folded as
above.

The Rust expression a generated Rust validator reads the scalar registry
from, of type `&'static Registry` of the scalar crate. A scalar crate that
adds its own scalars to superscalar's names the function that returns its
assembled registry, for example `acme_scalars::registry()`. Without it a
value of one of those scalars is refused as an unknown scalar.

### `schema_ir_go_module`

Default: `github.com/parable-work/superschematic/ir`

Go module path of the schema IR.

### `schema_runtime_go_module`

Default: `github.com/parable-work/superschematic/runtime/schema/go`

Go module path of the schema runtime.

### `schema_runtime_rust_crate`

Default: `superschematic-schema-runtime`

Cargo crate name of the Rust schema runtime: the error map, JSON type
checks and compiled patterns the validators of a generated Rust types
crate call. Generated code imports it as the identifier form of this name
(`superschematic_schema_runtime`).

### `versiongraph_go_module`

Default: `github.com/parable-work/superschematic/runtime/versiongraph/go`

Go module path of the version-graph core's Go binding. A generated ORM
imports it when its schema declares a version graph. The binding links
the core's static archive through cgo; the
[Go install page](/superschematic/install/go/#requirements) says how to
build it.

### `rules_go_module`

Default: `github.com/parable-work/superschematic/runtime/rules/go`

Go module path of the behaviors' core's Go binding and adapter (D103). A
generated Go ORM requires it when its schema has a table that composes
behaviors, on its fields or by `implements`: its repositories run their
creates, updates, deletes, each use's operations, each due deadline and
each change of a table's change queue through the core. The module links the core's static
archive through cgo: a release's archives tarball holds it and its header
(`CGO_LDFLAGS=-L<dir>/lib`), and in a checkout `scripts/rules-archive.sh`
builds it where cargo is (D82).

### `formulas_go_module`

Default: `github.com/parable-work/superschematic/runtime/formulas/go`

Go module path of the formula evaluator (#1314), which runs a Formulas
field's source in a sandbox. A generated Go server, job or worker requires
it when its database has a formula that gives its source
([Give a formula its source](/superschematic/guides/formulas/#give-a-formula-its-source)).
The module is Go alone and links no archive.

### `versiongraph_rust_crate`

Default: `superschematic-versiongraph-engine`

Cargo crate name of the version graph's Rust engine. A generated Rust
types crate depends on it when its schema declares a version graph, and
its typed facade (`src/versiongraph_<name>.rs`) imports it as the
identifier form of this name (`superschematic_versiongraph_engine`).

### `http_runtime_go_module`

Default: `github.com/parable-work/superschematic/runtime/http/go`

Go module path of the HTTP runtime.

### `http_runtime_rust_crate`

Default: `superschematic-http-runtime`

Cargo crate name of the HTTP runtime. Generated Rust API crates import
it as the identifier form of this name (`superschematic_http_runtime`).

A crate named here in place of the core's, such as a project's own
runtime crate that wraps `superschematic-http-runtime`, must define the
Cargo features the generated crates turn on in it, or Cargo cannot resolve
them:

| Feature | Turned on by |
| --- | --- |
| `server` | every generated Rust API crate, through its own default `server` feature |
| `identity` | an API crate that serves the user model |
| `postgres` / `sqlite` | an API crate with a database, by its dialect; a types crate's repositories, through its own `postgres` or `sqlite` feature |
| `identity-postgres` / `identity-sqlite` | an API crate with both a database and the user model, by its dialect |
| `http-client` | an API crate that calls another API, or whose OAuth server fetches Client ID Metadata Documents |

A wrapping crate forwards each to the core's crate:

```toml
[features]
default = ["server"]
server = ["superschematic-http-runtime/server"]
postgres = ["superschematic-http-runtime/postgres"]
```

The API crate turns them on with `default-features = false`, so the
wrapper's own defaults do not apply.

### `http_runtime_npm_package`

Default: `@superschematic/http-runtime`

npm package name of the TypeScript HTTP runtime. A generated TypeScript
API package imports its request pipeline from this package and from its
`/hono` entry point, and lists it as a peer dependency.

### `versiongraph_npm_package`

Default: `@superschematic/versiongraph`

npm package name of the TypeScript version-graph runtime: the core's wasm
build, the engine, its Postgres adapter and the facade base. A generated
TypeScript types package whose schema declares a version graph imports
the facade base from its `/facade` entry point and lists the package as a
dependency ([Use the engine from TypeScript](/superschematic/reference/version-graphs/#use-the-engine-from-typescript)).

### `rules_npm_package`

Default: `@superschematic/rules`

npm package name of the behaviors' core built for WebAssembly (D103). A
generated TypeScript types package whose database has a table that
composes behaviors (`status: Workflow<{ ... }>`, `implements Timers<Ticket,
{ ... }>`) imports its `initSync`
in `orm.ts`, which passes the core to the HTTP runtime's adapter, and
lists the package as a dependency.

### `formulas_npm_package`

Default: `@superschematic/formulas`

npm package name of the formula evaluator (#1314), which runs a Formulas
field's `source` in a sandbox. A generated TypeScript server whose
database has a table with such a field lists the package as a dependency,
makes the evaluator at startup and passes it to the repositories it
opens, which settle the field in the write's transaction
([Give a formula its source](/superschematic/guides/formulas/#give-a-formula-its-source)).

### `versiongraph_pypi_dist`

Default: `superschematic-versiongraph`

PyPI distribution name of the Python version-graph runtime: the core's
PyO3 binding, the engine, its Postgres adapter and the facade base. A
generated Python types package whose schema declares a version graph lists
it as a dependency ([Use the engine from Python](/superschematic/reference/version-graphs/#use-the-engine-from-python)).

### `versiongraph_python_module`

Default: `superschematic_versiongraph`

Python import name of the Python version-graph runtime. A generated
facade (`<module>/versiongraph_<name>.py`) imports the facade base from
its `facade` module.

### `ptr_go_module`

Default: `github.com/parable-work/superschematic/runtime/schema/go/ptr`

Go module path of the `ptr` helpers. They are a package of the schema
runtime, not a module of their own, unless you point this elsewhere.

### `schema_language`

Default: `Superschematic`

How generated readmes and the schema-file JSON Schema name the schema
language ("generated from `<schema_language>` definitions").

### `package_author`

Default: `superschematic`

Author field generated package manifests carry (`package.json`,
`pyproject.toml`, `setup.py`).

### `meta_schema_url_prefix`

Default: `superschematic://`

Prefix of the `$id` of the JSON Schemas the tool emits and validates
against (the schema-file document schema).

### `metadata_key_prefix`

Default: `superschematic.`

Prefix of every metadata key in the Arrow schemas the sql generator writes
for [projection views](/superschematic/reference/projections/):
`<prefix>scalar.canonical_name`, `<prefix>enum.values`,
`<prefix>projection.settings` and the rest. Set it to the namespace the
schemas' readers expect; the part after the prefix is fixed.

### `vendor_extension_prefix`

Default: `x-superschematic`

Prefix of the vendor-extension keys the generators write into OpenAPI
documents (`<prefix>-docs`, `<prefix>-reference`, `<prefix>-search`,
`<prefix>-sort`), SDK and MCP tool documents (`<prefix>-scalar`,
`<prefix>-reference`, `<prefix>-search`, `<prefix>-sort`), and
`values-schema.json` (`<prefix>`). `OpenAPIHook` and `ToolHook` still run
after prefix seeding and take precedence when they rename a key. The MCP
`_meta` key `superschematic/operation-guidance` is not an `x-` vendor
extension and keeps its default unless renamed by a `ToolHook`.

The value must start with `x-` followed by a letter or digit and any
number of letters, digits, `_` or `-` (`^x-[A-Za-z0-9][A-Za-z0-9_-]*$`).
Any other value fails the load.

### `identity_permission_prefix`

Default: `identity`

Prefix of the permissions the user model's `@userAdministration` routes
need: `<prefix>.users.read` and `<prefix>.users.write` for the user routes,
`<prefix>.roles.read` and `<prefix>.roles.write` for the role and grant
routes. The value takes a permission's form, segments of letters, digits,
`_` and `-` joined by dots; any other value fails the load.

### `history_actor_setting`

Default: `superschematic.history_actor_id`

The transaction-local Postgres setting the history trigger of a
`@versioned` table reads a delete's actor from. A delete tombstone's image
is the row before the delete, with its actor column set from this setting
when it is set, else left as the row had it. The actor column is
`deleted_by` when the table has one, else `updated_by`; a table with
neither records no actor. The ORM's hard deletes on such a table set the
setting to the context user for their statement and, inside a
transaction, clear it after. A statement of your own sets it with
`SELECT set_config('<setting>', '<user id>', true)`. When
`@versioned({ exclude })` names the actor column, the tombstone records no
actor and the generated hard deletes do not set the setting.

The value is a custom setting name: two or more identifiers (letters,
digits and `_`, not starting with a digit) joined by dots. Any other value
fails the load.

### `scalar_jsdoc_tag`

Default: unset (no tag line)

Name of a JSDoc tag the generated TypeScript types write above every
scalar-typed field, followed by the scalar's canonical name. With
`scalar_jsdoc_tag = "scalar"`, `types/types.ts` reads:

```ts
export interface User {
  /** @scalar Identity.UUID */
  id?: IdentityUUID | null;
  /** Display name shown across the product. */
  /** @scalar Identity.Name */
  name: IdentityName;
  isActive: boolean;
}
```

The tag line sits directly above the field, after the field's doc line
when it has one. Fields of a primitive, enum or object type get none.
`tsc` keeps the comment in the declaration files it emits, so a tool that
reads the `.d.ts` files can find each field's scalar without the IR.

The value is the tag name without the `@`: letters, digits and `_`, not
starting with a digit. Any other value fails the load. Unset, the types
carry no tag line; unlike most keys, an empty value has no default to fall
back to.

### `model_input_schema_budget`

Default: unset (no model-facing schema)

The size, in characters of compact JSON, a visible MCP tool's definition
may reach in the schema a model is shown for it. Set, every SDK's
`tools/schema.json` (the Rust SDK's only with its tool dispatch) gives
each visible tool a `modelInputSchema` beside `parameters`: shapes used
twice or more written once under `$defs`, descriptions that only restate
a name left out, no vendor keys, and, past the budget, the largest named
shapes cut to a stub that `modelInputSchemaFull` spells out
([The model-facing schema](/superschematic/reference/mcp-tools/#the-model-facing-schema)).

```toml
model_input_schema_budget = 7000
```

The value is a whole number of characters. A negative value fails the
load; unset or `0` writes neither key.

### `tool_any_json_null`

Default: `"nullable"`

When the type list the SDK tool documents write for an argument property
of the internal `any` type (`Generic.JSON`) holds `null`. `"nullable"` is
the core's (D14, amended): the five other JSON types, and `null` only for
a nullable property, as for any other type:

```json
"payload": {"x-superschematic-scalar": "Generic.JSON", "type": ["object", "array", "string", "number", "boolean"]}
```

`"always"` writes all six for every such property, nullable or not, at
any depth, in `parameters` and in the
[model-facing schema](/superschematic/reference/mcp-tools/#the-model-facing-schema),
for a server whose argument checks expect that list:

```toml
tool_any_json_null = "always"
```

```json
"payload": {"x-superschematic-scalar": "Generic.JSON", "type": ["object", "array", "string", "number", "boolean", "null"]}
```

The input schema digest hashes the list the documents write, unless a
tool hook sets `ToolKeys.DigestInternalTypes`, whose digest is the same
under either value. Any other value fails the load.

### `type_comments`

Default: `attached`

How the TypeScript reader reads the comment of a declaration: a class, an
interface, a type alias or an enum. `attached` reads the comments that no
blank line parts from it, without the rules and banners that mark a
file's sections. `leading` reads every comment above it, up to the
previous token, as written: a comment that a blank line parts from it, a
rule and a banner are all part of it. A field, a method and an enum member
read their comment as `attached` says under either value. Every output
that carries a comment carries what the reader reads: the doc comments
of the generated code, the descriptions of the OpenAPI and JSON Schema
documents, and a table's `COMMENT ON TABLE`.

Set `leading` when the schemas' comments came from a compiler that read
them that way, so the comments in a database's catalog stay the same.
Any other value fails the load.

### `private_remarks`

Default: `keep`

`drop` leaves each `@privateRemarks` section out of every comment the
TypeScript reader reads, as TSDoc leaves it out of the published docs. A
section runs from the line that starts with the tag to the next line that
starts with another block tag (an `@` and a letter), or to the end of the
comment, and the empty lines it leaves at the end go with it. `keep`
reads the section as the rest of the comment. Any other value fails the
load.

### `values_schema_without_env_vars`

Default: `write`

Whether a service that declares no `@envVars` class writes
`values-schema.json`. Such a service can still have variables to list:
the fields its edges derive, such as its database connection, its
callers field, or its client versions. `write` lists them, for a
deployment outside a stack to set.

`skip` writes `values-schema.json` only for a service with an `@envVars`
class of its own, and a build removes the one an earlier build wrote. A
project whose deployment tooling reads the file as the service's
`@envVars` schema sets it.

```toml
values_schema_without_env_vars = "skip"
```

The generated loaders, `config.go`, `config.rs` and `config.ts`, are the
same under either value and still read every derived field. Any other
value fails the load.

### `behaviors`

Default: unset

The directory of the project's own behaviors, relative to the schemas
root, as `behaviors = "behaviors"`. It holds the classes of its
`*.behavior.ts` files, which the TypeScript reader reads through the
`tsconfig.json` beside them, and the declarations its `*.behavior.json`
and `*.behavior.yaml` files hold as data. Every command registers them
before it reads a schema, so a table implements one as it implements a
behavior of the core. Each is named `<prefix>.<Name>`. The
[extension guide](/superschematic/extending/write-an-extension/#a-behavior-declared-by-a-class)
says how to write one. Unset, the project declares none. An absolute path,
or one that is not clean, fails the load.

### `auth_provider`

Default: `session`

Registered auth provider the api generator renders with. The core
registers `session`. An extension that registers another provider names
it here. The installed `superschematic` links two:
[`keyauth`](/superschematic/guides/keyauth/), keypair request signing, and
[`oidc`](/superschematic/guides/oidc/), access tokens from an OpenID
Connect issuer. A value no linked extension registered is a `Finalize`
error.

### `authoring_packages`

Default:

```
[
  "@superschematic/api",
  "@superschematic/db",
  "@superschematic/deploy",
  "@superschematic/schema",
  "@superschematic/schema-config",
  "superscalar",
]
```

npm packages whose exports the TypeScript frontend treats as toolchain.
Decorators and type wrappers must resolve from one of them. An empty
list in the file falls back to this default; the scalar package is
always appended if missing.

### `package_aliases`

Default: unset (every specifier is its own declaring package)

Map from an import specifier a schema may write to the authoring package
that declares the symbols it re-exports. A distribution that republishes
the core packages under its own names writes:

```toml
authoring_packages = ["@acme/api", "@acme/db", "@acme/schema", "@acme/schema-config", "@acme/scalars"]

[package_aliases]
"@acme/api" = "@superschematic/api"
"@acme/db" = "@superschematic/db"
"@acme/schema" = "@superschematic/schema"
"@acme/schema-config" = "@superschematic/schema-config"
"@acme/scalars" = "superscalar"
```

The loader resolves symbols to their declaring package. The writer and
diagnostics use the author's spelling (the alphabetically first alias
that maps to a declaring package). A `schema.config.ts` may import the
config package under any specifier that resolves to
`@superschematic/schema-config`; the loader goes by what a name resolves
to. The generated service sentinels import it under the author's
spelling too.

## `[cache]`

Both keys are optional. The zero value keeps the platform default root
and hashes no extra files.

### `cache.root`

Default: unset (XDG cache directory, under `superschematic/build`)

Build cache directory. `~` expands. `SUPERSCHEMATIC_BUILD_CACHE_DIR`
overrides it, and `--cache-root` overrides both.

### `cache.inputs`

Default: unset (no extra files)

Repo-relative files hashed into every `build-all` cache key alongside the
schema tree, the tool digest and the workspace lockfile: files generation
reads that live outside the schema tree. The repository root is the
parent of the schemas root. An absolute entry is an error that names it,
such as `cache.inputs[0]`.

## `[paths]`

In-tree locations generated modules point path dependencies at (`go.mod`
replace, Cargo `path`, npm `file:`). Every key is optional and
repo-relative. The repository root is the parent of the schemas root. An
absolute value is an error that names the key. An unset key emits no path
dependency, so the generated manifest resolves the published module; set
the key until that module is published. For a Go runtime module, a
release of superschematic pins an unset key's module in every generated
`go.mod` to itself: superschematic's modules at the release's tag and the
scalar library's Go module at the version the release links. A binary
built from a checkout pins nothing, and those `go.mod` files require
versions no module proxy serves.

### `paths.scalar_go`

Default: unset. This repository's own file sets
`third_party/superscalar/go`.

Directory of the scalar library's Go module (`go.mod`). A stack's server
Dockerfiles build superscalar's static archive, and the version graph's,
from the checkout that holds it. Unset, a release of superschematic pins
the module to the version the release links, and its server Dockerfiles
download the archives the release ships
([Stacks](/superschematic/guides/stacks/)); a binary built from a
checkout writes no Dockerfile.

### `paths.scalar_typescript`

Default: unset. This repository's own file sets
`third_party/superscalar/bindings/typescript`.

Directory of the scalar library's npm package (`package.json`). Unset, a
generated TypeScript types package depends on `superscalar` with `*`,
which fails `bun install` with a 404 until superscalar publishes the
package.

### `paths.scalar_rust`

Default: unset. This repository's own file sets
`third_party/superscalar/crates/core`.

Directory of the scalar library's Rust crate (`Cargo.toml`).

### `paths.schema_ir`

Default: unset. This repository's own file sets `ir`.

Directory of the schema IR Go module.

### `paths.schema_runtime_go`

Default: unset. This repository's own file sets `runtime/schema/go`.

Directory of the schema runtime Go module.

### `paths.schema_runtime_rust`

Default: unset. This repository's own file sets `runtime/schema/rust`.

Directory of the Rust schema runtime crate. Unset, a generated Rust types
crate names the crate's version instead of a path.

### `paths.versiongraph_go`

Default: unset. This repository's own file sets `runtime/versiongraph/go`.

Directory of the version-graph core's Go binding module.

### `paths.rules_go`

Default: unset. This repository's own file sets `runtime/rules/go`.

Directory of the behaviors' core's Go module (D103). With this key set, a
generated Go ORM whose schema has a table that composes behaviors
replaces the module with the checkout, where the module links the archive
`scripts/rules-archive.sh` stages under its `lib/<goos>_<goarch>`, and so
do a Go API over such a database and the server, job or worker that
serves it, a `@behaviorWorker` that runs its deadlines and changes among them. A Go
server's image then builds the archive in a `rules` stage, from the
engine's Cargo workspace of the checkout the module lies
in (its `runtime/engine/rust`), and generated CI stages it with the
checkout's `scripts/rules-archive.sh` before it builds the server.
Unset, each requires the module's pinned version, as a release's build
does, whose archives tarball holds the archive; a build from a checkout
(one that sets `scalar_go`) then writes such a server no Dockerfile and
says why.

### `paths.formulas_go`

Default: unset. This repository's own file sets `runtime/formulas/go`.

Directory of the formula evaluator's Go module (#1314). With this key set,
a generated Go server, job or worker whose database has a formula that
[gives its source](/superschematic/guides/formulas/#give-a-formula-its-source)
replaces the module with the checkout, and its image's build context holds
it. Unset, the entrypoint requires the module's pinned version, as a
release's build does; a build from a checkout (one that sets `scalar_go`)
then writes such a server no Dockerfile and says why.

### `paths.versiongraph_typescript`

Default: unset. This repository's own file sets
`runtime/versiongraph/typescript`.

Directory of the TypeScript version-graph runtime's npm package
(`package.json`). A generated TypeScript types package whose schema
declares a version graph depends on it with a `file:` spec. Unset, the
dependency is `*`, and until the first release the registry's
`@superschematic/versiongraph` is version 0.0.0, which holds the name and
no code: `bun install` takes it, and a server over a graph fails when it
runs. So until then set this key whenever a schema declares a graph;
`superschematic init` writes it, with `versiongraph_go`,
`versiongraph_rust` and `versiongraph_python`, from the checkout it
names.
The image of a TypeScript server that serves a version graph's
operations (`@graphOperations`) builds the core's WebAssembly module from
the crate beside this package, `../rust`, so the build context holds
both; unset, the server gets no Dockerfile.

### `paths.versiongraph_rust`

Default: unset. This repository's own file sets
`runtime/versiongraph/rust-engine`.

Directory of the version graph's Rust engine crate. Unset, a generated
Rust types crate names the crate's version instead of a path.

### `paths.rules_adapter_rust`

Default: unset. This repository's own file sets
`runtime/engine/rust/rules-adapter`.

Directory of the behaviors' adapter for a Rust server,
`superschematic-rules-adapter` (D103). A generated Rust API crate that
serves a table's behavior operations
([A table's behavior operations](/superschematic/guides/api-routes/#a-tables-behavior-operations))
or runs a table's deadlines and changes from a `@behaviorWorker`
([The worker](/superschematic/guides/api-routes/#the-worker))
depends on it by path, with its `postgres` feature, and the image of its
server and of the worker holds the adapter's Cargo workspace. The crate
is unpublished, so the build refuses such an API while this key is
unset.

The Rust types crate of a database with a table that composes behaviors
depends on it by path too, behind its `postgres` and `sqlite` features:
its repositories write such a table through the core, by the adapter's
module for each dialect (D116). While this key or `rules_behaviors_rust`
is unset, the crate depends on neither and binds no core, the build warns
of the tables, and a create, an update and a delete of their rows are
refused.

### `paths.rules_behaviors_rust`

Default: unset. This repository's own file sets
`runtime/engine/rust/rules-behaviors`.

Directory of the behaviors ported onto the core,
`superschematic-rules-behaviors` (D103), whose core the same Rust API
crate runs its behavior operations on, beside `rules_adapter_rust`, and
whose core a database's Rust types crate binds to its repositories (D116).
Unpublished too: the build refuses such an API while this key is unset.

### `paths.formulas_rust`

Default: unset. This repository's own file sets
`runtime/engine/rust/formulas`.

Directory of the formula evaluator for a Rust server,
`superschematic-formulas` (#1314). A generated Rust server, job or worker
whose database has a formula that
[gives its source](/superschematic/guides/formulas/#give-a-formula-its-source)
depends on it by path, beside `rules_adapter_rust`, which settles the
formula with it, and the server's image holds its Cargo workspace. No
other generated crate depends on it. Unpublished too: the build refuses
such an API while either key is unset.

### `paths.migrate_rust`

Default: unset. This repository's own file sets `runtime/migrate/rust`.

Directory of the migration runner a binary links,
`superschematic-migrate` (D116). The crate of an environment on the
`embedded` target depends on it by path, and migrates each database's
SQLite file with it as the binary starts, from the plans it carries. The
crate is unpublished, so the build writes no embedded crate while this
key is unset, and says so.

### `paths.versiongraph_python`

Default: unset. This repository's own file sets
`runtime/versiongraph/python`.

Directory of the Python version-graph runtime (`pyproject.toml`). A
generated Python types package whose schema declares a version graph
names it as a uv path source (`[tool.uv.sources]`); unset, the dependency
has no source and resolves from the index.

### `paths.http_runtime_go`

Default: unset. This repository's own file sets `runtime/http/go`.

Directory of the HTTP runtime Go module.

### `paths.http_runtime_rust`

Default: unset. This repository's own file sets `runtime/http/rust`.

Directory of the HTTP runtime Rust crate.

### `paths.http_runtime_typescript`

Default: unset. This repository's own file sets
`runtime/http/typescript`.

Directory of the HTTP runtime's npm package (`package.json`). The
generated TypeScript API packages, and the implementations the scaffold
writes, depend on `@superschematic/http-runtime` with `*`; with this key
set, the output root's Bun workspace overrides that with a `file:` path
to the checkout, which the install copies from its `dist/`, so build the
runtime first (`bun install && bun run build` in
`runtime/http/typescript`). Unset, the install fetches the package, which
fails with a 404 until it is published.

### `paths.rules_typescript`

Default: unset. This repository's own file sets
`runtime/rules/typescript`.

Directory of the behaviors' core's npm package (`package.json`, D103). A
generated TypeScript types package whose database has a table that
composes behaviors depends on `@superschematic/rules` with `*`; with this
key set, the output root's Bun workspace overrides that with a `file:`
path to the checkout, which the install copies from its `dist/`, so build
it first (`bun install && bun run build` in `runtime/rules/typescript`,
which builds the core's wasm module with cargo). A TypeScript server or
worker that opens such a database's repositories, a `@behaviorWorker`
among them, needs it for its image, which builds
the wasm module in a `rules` stage from the engine's Cargo workspace of
the checkout the package lies in and emits the package's `dist/`;
unset, the build writes the server no Dockerfile and says why. Generated
CI builds the package before it checks such a server.

### `paths.formulas_typescript`

Default: unset. This repository's own file sets
`runtime/formulas/typescript`.

Directory of the formula evaluator's npm package (`package.json`,
#1314). A generated TypeScript server, job or worker whose database has a
formula that [gives its source](/superschematic/guides/formulas/#give-a-formula-its-source)
depends on `@superschematic/formulas` with `*`; with this key set, the
output root's Bun workspace overrides that with a `file:` path to the
checkout, which the install copies from its `dist/`, so build it first
(`bun install && bun run build` in `runtime/formulas/typescript`). Such a
server needs the key for its image, whose build stage emits the
package's `dist/`; unset, the build writes the server no Dockerfile and
says why. No release publishes the package yet. Generated CI builds it,
with `bun install --frozen-lockfile && bun run build` in the directory the
key names, before it checks or bundles such a server.

### `paths.ptr`

Default: unset.

Directory of the `ptr` Go module when it is a module of its own rather
than a package of the schema runtime.

### `paths.build_context`

Default: unset, the repository root. `examples/acme-shop` sets `../..`.

The build context of a stack's server images: the directory the generated
`Dockerfile` copies from, and the root `stack build` and `stack deploy`
archive for each build
([The commands](/superschematic/guides/stacks/#the-commands)). Every
module a server's `go.mod` replaces must lie under it, or the server gets
no `Dockerfile`. Set it when the runtime modules the other keys name lie
above the repository root, as in an example inside a checkout of
superschematic.

## `[deps]`

### `deps.copy`

Default: unset (the graph is written only to `<output-root>/.deps.json`)

Repo-relative path that `build-all` also writes the dependency graph of
the generated packages to, byte for byte. The repository root is the
parent of the schemas root, as for `[paths]`. An absolute value is an
error. The output root is usually ignored by version control; a copy
outside it can be committed, so CI or a pin tool reads the graph without
building. `--deps-copy` overrides it and may be absolute. The key is not
part of the build cache key: moving the copy rebuilds nothing.

## `[derived_fields]`

How the config fields an API's edges derive in a stack are named: the
API's database connection, the endpoint of each API it `calls`, the
connection of each bucket it lists in `buckets`, and of each memory store
it lists in `memoryStores`
(see [What an API gets from its edges](/superschematic/guides/stacks/#what-an-api-gets-from-its-edges)). In each template `{SERVICE}` is the
DB, called API, Bucket or MemoryStore service's name in upper snake case, and the rest
of the template holds upper-case letters, digits and underscores. A
platform sets each field as one environment variable per member of its
value (`SHOP_DB_DATABASE_URL`, `SHOP_API_SERVICE_CREDENTIAL_SOURCE`,
`SHOP_MEDIA_BUCKET_NAME`, `SHOP_CACHE_MEMORY_STORE_URL`), and the loader refuses an `@envVars` field
named after one.

### `derived_fields.database`

Default: `{SERVICE}_DATABASE`

The field of an API's database: its `authDb`, or its one DB-kind
dependency. An API has one database, so this template alone may leave
`{SERVICE}` out: `DATABASE` gives the field `DATABASE`, which a platform
sets as `DATABASE_URL` or the `DATABASE_CLOUD_SQL_*` variables, whatever
the database is named.

### `derived_fields.service`

Default: `{SERVICE}_SERVICE`

The field of each API an API `calls`.

### `derived_fields.bucket`

Default: `{SERVICE}_BUCKET`

The field of each bucket an API lists in `buckets`
([Buckets](/superschematic/guides/buckets/)).

### `derived_fields.memory_store`

Default: `{SERVICE}_MEMORY_STORE`

The field of each memory store an API lists in `memoryStores`, its
`rateLimitStore` among them
([Memory stores](/superschematic/guides/memory-stores/#what-an-api-gets)).
Its variables are the field's name followed by `_STORE`, `_URL`, `_CA`,
`_AUTH` and `_MEMBER`: `SHOP_CACHE_MEMORY_STORE_URL`, and so on. None
set is a disabled store.

A MemoryStore service's definitions take the names of its types output,
since they are that output (D75):

| Language | Name | `shop-cache` with the defaults |
| --- | --- | --- |
| Go | the module `<go_module_root>/types/go/<name>`, its package the name without hyphens or underscores | `example.com/schemas/types/go/shop-cache`, package `shopcache` |
| TypeScript | the package `<npm_scope>/<name>-types` | `@schemas/shop-cache-types` |
| Rust | the crate `<rust_crate_prefix><name>-types` | `schemas-shop-cache-types`, `schemas_shop_cache_types` in a `use` |

No key of the naming file changes the names the store holds. A full name
is the store's name, then `:` and the declaration's name, then `:` and
each part's wire string: `shop-cache:product-changed:<productId>`. In a
member of a parameterized environment the store's name is followed by
`@` and the member's: `shop-cache@pr123:product-changed:<productId>`.

## `[implementation_paths]`

Where each API service's implementation lives, per language, and each
site's code, as a path from the repository root (the parent of the
schemas root) in which `{service}` is the service's name. A stack's build writes a missing
implementation there for each API its servers serve, and
`build --scaffold` and `build-all --scaffold` for each Go, TypeScript or
Rust API built. A server's generated entrypoint imports the implementation
from there. An absolute path, or one without `{service}`, is an error.

### `implementation_paths.go`

Default: `go/{service}`

The Go package of the implementation, whose `New(deps Deps)
(Implementations, error)` the generated API's `Constructor` types.

### `implementation_paths.typescript`

Default: `typescript/{service}`

The npm package of the implementation, whose `create` the generated API
package's `Constructor` types. The scaffold names it
`<npm_scope>/<service>-implementation`, a name you may change. The
output root's Bun workspace has every directory the template matches,
with `*` for `{service}`, as a member, so keep other packages out of
them.

### `implementation_paths.rust`

Default: `rust/{service}`

The crate of a Rust API's implementation (D57), whose `create(deps)`
returns the `Handlers` the generated API crate's `deps` module declares.
The scaffold writes it once, a `Cargo.toml` and `src/lib.rs`, never into a
directory that holds a `Cargo.toml`. It names the crate
`<rust_crate_prefix><service>-implementation`, a name you may change, and
depends on the API crate and the HTTP runtime by path.

### `implementation_paths.go_app`

Default: `apps/{app}`

The Go package of an app of a Go API (D78, #654), the program a stack runs for
an `@app` class: `{app}` is the class's name in kebab case, and `{service}`,
when the template holds it, the API's name. The template must hold `{app}`,
since each app has a package of its own. The package declares
`func Serve(ctx context.Context, parts api.<App>Parts) error`. A stack's build
scaffolds it once when it is missing (with a `go.mod` when no enclosing module
holds it), and refuses a package that declares no `Serve`.

### `implementation_paths.typescript_app`

Default: `apps/{app}`

The TypeScript package of an app of a TypeScript API (D78, #654), the program
a stack runs for an `@app` class: `{app}` is the class's name in kebab case,
and `{service}`, when the template holds it, the API's name. The template must
hold `{app}`, since each app has a package of its own. The package exports
`export async function serve(parts: <App>Parts): Promise<void>`. A stack's
build scaffolds it once when it is missing, naming it
`<npm_scope>/<api>-<app>-app`, and refuses a package that exports no `serve`.

### `implementation_paths.rust_app`

Default: `apps/{app}`

The crate of an app of a Rust API (D78), the program a stack runs for an
`@app` class: `{app}` is the class's name in kebab case, and `{service}`,
when the template holds it, the API's name. The template must hold
`{app}`, since each app has a crate of its own. The crate is a library
that exports `pub async fn serve(parts: <api crate>::apps::<App>Parts) ->
std::io::Result<()>`. A stack's build writes it once when it is missing,
a `Cargo.toml` naming it `<rust_crate_prefix><api>-<app>-app` and a
`src/lib.rs` whose `serve` answers every request with 501, and refuses
one whose `src/lib.rs` declares no `serve`. Each build copies it into
the output root's `impl/`, its path dependencies re-based there, and the
app's entrypoint depends on that copy
([Apps](/superschematic/guides/stacks/#apps)).

### `implementation_paths.site`

Default: `web/{service}`

The package of a Site service's code, a static site (D55). Every build of
the site writes its typed browser config there, `config.generated.ts`,
and scaffolds the package once when the directory is missing, naming it
`<npm_scope>/<service>-site`. The output root's Bun workspace has every
directory the template matches as a member, as it has the TypeScript
implementations, so the site imports the SDKs of the APIs it calls with
`workspace:*`. A stack's provisioner and deploy build the site there. The
scaffold's `package.json` names the generated packages by their paths from
the site, so that
[`bun add` works in it](/superschematic/guides/static-sites/#add-a-dependency-or-a-shadcn-component):
when you change the template and move a site, change those paths.

### `implementation_paths.typescript_packages`

Default: unset

Further directories of the project's own TypeScript packages: a one-off
job, a tool, a script that reads the database through the generated
repositories. Each entry is a path from the repository root in which `*`
stands for any run of characters in one directory's name:

```toml
[implementation_paths]
typescript_packages = ["jobs/*", "tools/ledger-import"]
```

The output root's Bun workspace has every directory an entry matches as a
member, after the implementations, the sites and the apps. A package
there depends on a generated package, or on an implementation, with
`workspace:*`:

```json
{
  "name": "@acme/ledger-import",
  "private": true,
  "dependencies": {
    "@acme/shop-db-types": "workspace:*",
    "@acme/shop-api-sdk": "workspace:*"
  }
}
```

`bun install` in `schemas/dist` then links the generated package into the
package's `node_modules`, so the package reads what the last build wrote
without another install, where a `file:` dependency would hold a copy of
the build before. As for an implementation, add a dependency to the
package's `package.json` and install in `schemas/dist`: an install or a
`bun add` inside the package does not find the workspace's root, which
is not above it. A package that depends on SDKs and types packages alone
can list them as a site does, and then
[takes `bun add`](/superschematic/guides/static-sites/#add-a-dependency-or-a-shadcn-component).

The packages are members of the default output root's workspace alone,
`schemas/dist`, as the implementations and the sites are. A build of
some services leaves a package out of the workspace while a generated
package it depends on is not on disk, as it leaves out an implementation
([TypeScript](/superschematic/install/typescript/)). A server's image,
and the copies another output root builds against, hold the packages a
server, job or worker imports, and none of these: keep what an
implementation imports in the implementation's own package.

An entry is refused when it is absolute, leaves the repository root
(`../`), starts with `!`, holds `**`, `?`, `[`, `]`, `{` or `}`, or is
listed twice.

## `[sql]`

What the DDL of a DB service adds to a column beyond its type, and the
text of the errors its triggers raise. The defaults are the core's DDL
([Database tables](/superschematic/guides/database-tables/)). A project
whose databases another compiler built sets these keys, so that the
`create.sql` a build writes gives the catalog those databases hold.
`migrate plan` reads the same table, so a plan and `create.sql` agree.
Verification and the Rust ORM read it too: a required column that the
DDL gives no default is one an insert must write.

### `sql.column_checks`

Default: `on`

`on` gives an enum column the `CHECK` of its members' values, a number or
text column the `CHECK` of its `Validate` bounds, and a JSON column the
`CHECK` of the kind of JSON its type says. `off` gives no column a `CHECK`,
so the generated validators alone hold those rules. Any other value fails
the load.

### `sql.column_defaults`

Default: `on`

`on` gives a required field's column the `DEFAULT` of its `Default<T, V>`
when `V` is text, a number, a boolean, an enum member or JSON. `off` gives it
none, so the decoders fill the default in, and the Rust ORM writes it
into each insert that leaves the member unset, as it writes an enum's.
`Default<T, "now">` is a `DEFAULT` under either value. Any other value
fails the load.

### `sql.now_defaults`

Default: `declared`

`declared` gives a required date, time or timestamp column the time of
the insert only where something says so: an audit timestamp, a column of
a table the loader adds, or a field declared `Default<T, "now">`.
`required` gives it to every required date, time or timestamp column that
has no other default. Any other value fails the load.

### `sql.state_guard_terminal`

Default: `{column} is terminal at %: it cannot move to %`

The message the Postgres guard of a `@stateMachine` raises for a move out
of a terminal state. `{column}` is the guarded column as `table.column`,
and the two `%` signs are the old value and the new one, in that order.
A value with another number of `%` signs, or with a line break, fails the
load. SQLite's guard keeps its fixed message, since its `RAISE` takes a
literal.

### `sql.state_guard_refused`

Default: `{column} cannot move from % to %`

The message the Postgres guard raises for a move the machine does not
list, with the placeholders of `sql.state_guard_terminal`.

### `sql.projection_timestamptz`

Default: `utc`

The Arrow type a [projection](/superschematic/reference/projections/)
gives a `TIMESTAMPTZ` column, in its `<relation>.arrow.json` and as the
`arrowType` of its `<relation>.docs.json`.

`utc` is `Timestamp(Microsecond, "UTC")`, which keeps the column apart
from a `TIMESTAMP` one, `Timestamp(Microsecond, None)`.

`naive` gives a `TIMESTAMPTZ` column `Timestamp(Microsecond, None)` too,
and the items of a `TIMESTAMPTZ[]` column with it: the value is the
instant's UTC wall clock. A project whose readers hold every date-time
as one physical Arrow type, or whose client cannot read a zoned
timestamp, sets it.

```toml
[sql]
projection_timestamptz = "naive"
```

The view, its column and the column's metadata are the same under
either value. Any other value fails the load.

## `[go]`

Shapes of the generated Go types and ORM. The defaults are the core's
output. A project whose hand-written Go code another compiler's output
shaped sets these keys, so that code compiles and behaves the same.

### `go.limit_constants`

Default: `off`

`on` writes, after each Go type, an untyped constant for each limit a
field declares with `Validate<T, {...}>`: `<Type><Field>MinLength`,
`MaxLength`, `Min`, `Max`, `ListMin` and `ListMax`, such as
`OrderNotesMaxLength = 2000`. The value is the bound `Validate` checks:
the field's limit merged with its scalar's, the larger minimum and the
smaller maximum. A length counts Unicode code points. A module that
aliases a dependency's type aliases its constants beside it.

It also writes `argument_limits.go` in the types package of a schema
whose operations declare limits on their arguments: one untyped constant
for each limit an argument declares with `Validate<T, {...}>`. The name
is the operation's handler name in the router without `Handler`, then the
argument and the kind: the `ids` argument of `CatalogQueries.listItems`,
`Validate<Identity.UUID[], { listMin: 1; listMax: 100 }>`, gives
`CatalogListItemsIdsListMin = 1` and `CatalogListItemsIdsListMax = 100`.
The value is the argument's own bound, the one the router checks. It is
not merged with the scalar's.

Two constants with one name, or a constant with the name of a type, enum
or union, fail the build. `off` writes none. Any other value fails the
load.

### `go.optional_zero`

Default: `omit`

How a generated Go type holds a single optional field of a boolean, a
number, a string or an integer scalar, such as `Generic.Int64`. `omit` is
the core's rule
([Required, nullable and optional](/superschematic/guides/modeling-types/#required-nullable-and-optional)):
a `number` or a `string` is its value, left out when empty, and so is an
integer scalar or a `boolean` with a default.

`keep` keeps every value a payload states. A field whose value type would
drop an explicit `0`, `""` or `false`, or read an explicit `null` as its
default, is a pointer instead:

| Optional field | `keep` |
| --- | --- |
| a scalar, with or without a default | `*T` |
| `boolean` or `number` without a default | `*bool`, `*float64` |
| `boolean`, `number` or `string` whose default is not `false`, `0` or `""` | `*bool`, `*float64`, `*string`, outside an `@envVars` class |
| `number` or `string` whose default is `0` or `""`, `string` without a default | the value, left out when empty |

An absent key decodes to a pointer to the default, and an explicit `null`
to `nil`: the default does not apply. In an `@envVars` class a field with
a default stays its value, since an unset variable is absent and never
null; one whose default is not its zero value is always written. The ORM
reads and writes each column into the type's shape, the env loader
assigns it, and the Go server's `@tableOperation` handlers copy it
between the API's types and the rows. Any other value fails the load.

A value left out when empty cannot be sent as `""` or `0`. In the body of a
create or an upsert, over a column that needs a value, the server then reads a
member left out, which is a 400 or the default
([What a view holds](/superschematic/guides/api-routes/#what-a-view-holds)).
`keep` lets a Go caller state a number's `0`. For an empty string without a
default, and under `omit`, declare the member required, whose value is always
written.

### `go.validate_json_scalars`

Default: `on`

Whether a generated Go type's `Validate()` hands the values of a field of
a JSON-like scalar to the scalar's validators. A JSON-like scalar is one
whose name's last segment is `JSON`, or whose type mapping in some
language is a JSON object or a dictionary (`object`, `json`, `jsonb`,
`dict`, `interface{}`, `Record<...>`). Of those, the Go types hand values only to
a JSON-object scalar's validators: a scalar whose `json_schema` mapping is
`object`, with no pattern or length, such as `Generic.StringMap`,
`Geo.Location` or a scalar library's schema-document scalar. Its Go value
is the scalar package's own type, which has `Validate` and
`ValidateRequired`. `Generic.JSON` and the other JSON-like scalars have
none, under either value.

`on` checks each value of a JSON-object scalar with superscalar, alone, in
a list, a list of lists or a map: `Validate()` calls the scalar's
`ValidateRequired` or `Validate` on the Go value, and `UnmarshalJSON`
checks the value's JSON, which shows what `encoding/json` drops (an
unknown, missing or repeated key).

`off` checks none of those values, at decode or in `Validate()`, so a
value the scalar's validator refuses, such as a schema document with no
types or a `Geo.Location` out of range, decodes and passes. A project
whose code stores and reads such values, and relies on `Validate()`
passing, sets it:

```toml
[go]
validate_json_scalars = "off"
```

What `Validate()` still checks of such a field:

- A required field that holds no value is `required`: a nil list, a nil
  map, or a single value whose Go value is nil (a nil
  `GenericStringMap`). A single value held as a Go struct, such as a
  `GeoLocation`, is always present, since its zero value is a value.
- The field's own `Validate<T, {...}>` list bounds, `listMin` and
  `listMax`, and an inner list of a list of lists that is null.
- A null element of a list is refused at decode, as for every list.

The rules copied from the scalar are dropped with its validators. The key
changes the Go types alone: the Go API router and the Go SDK check an
operation's own scalar arguments as they did, and the other targets'
validators are not changed. Any other value fails the load.

### `go.decode_state_fields`

Default: `on`

Whether a generated Go struct carries unexported fields in which its
`UnmarshalJSON` records what its `Validate()` reports and its Go values
cannot show. `on` writes, on a type that needs them:

- `jsonObjects`, for a field of a JSON-object scalar: what superscalar
  refused in the field's JSON, which `encoding/json` dropped, and a
  required value held as a Go struct (`Geo.Location`) that the JSON left
  absent or null.
- `durations`, for a field of a duration scalar (`Temporal.Duration`): a
  text the scalar's rules refuse but Go's duration parser reads, such as
  `"+1s"`.
- `requiredStrings`, for a required builtin `string`: one the JSON left
  absent or null, which `encoding/json` leaves as `""` like an explicit
  empty string.

`off` gives each struct exported fields only, so code that walks a struct's
fields through `reflect` and calls `Interface()` on each does not panic,
and a decoded value compares equal, with `reflect.DeepEqual`, to the same
value built in Go:

```toml
[go]
decode_state_fields = "off"
```

`Validate()` then checks the Go values alone, as it checks a value built
in Go, and gives up what the records showed:

- A JSON-object scalar value whose JSON had a key superscalar refuses
  passes when its Go value does, and a required `Geo.Location` left absent
  or null reads as `{"lat":0,"lon":0}`, a value.
- A duration text the scalar's rules refuse passes when the value Go's
  parser reads from it does. `UnmarshalJSON` still reads each text as
  every validator reads it, so a value is the core's.
- A required `string` left absent or null is `""`, which passes as an
  explicit `""` does. Its own `Validate<>` rules, such as `minLength`,
  still apply to `""`.

Encoding, decoding and every field's type are the same under either
value. Any other value fails the load.

### `go.json_list_null_elements`

Default: `refuse`

What a generated Go type's `UnmarshalJSON` does with a null element of a
list of `Generic.JSON` (`[]GenericJSON` or `[][]GenericJSON`), or of any
scalar whose `json_schema` mapping is `any`.

`refuse` is the core's rule: a list element is never null, so the decode
fails and names the element (`items[1]: null element`).

`keep` decodes a null element as the JSON null token,
`GenericJSON("null")`, which `Validate()` passes and the list writes back
as `null`:

```toml
[go]
json_list_null_elements = "keep"
```

A list of any other element type, a JSON-object scalar's included, refuses
a null element under either value, since its Go value has no null apart
from its zero value. A null inner list of a list of lists is not an
element: it decodes to a nil list, which `Validate()` reports. A map's
values are not checked under either value. Any other value fails the
load.

The Go ORM follows the key too (#1126). Under `keep`, a row read, a
history read (`GetVersions`), the scan of a native `JSONB[]` column and a
write keep a null element of a `Generic.JSON` list; under `refuse` each
fails on it, as the generated types do.

### `go.list_null_elements`

Default: `refuse`

What a generated Go type's `UnmarshalJSON` does with a null element of any
list field, `T[]` or `T[][]`, of every element type.

`refuse` is the core's rule: a list element is never null, so the decode
fails and names the element (`refs[0]: null element`).

`zero` leaves the element to `encoding/json`, which decodes it as the
element type's zero value: `""` in a list of strings, `0` in a list of
numbers, an empty struct in a list of objects. A project whose Go code
another compiler's output shaped, and whose readers hold the decoder to
that compiler's, sets it:

```toml
[go]
list_null_elements = "zero"
```

An element type whose own `UnmarshalJSON` refuses null still refuses it
under `zero`: a `@strictJSON` type (`decode <Type>: expected an object`)
and a union's wrapper. A list whose null elements
[`go.json_list_null_elements`](#gojson_list_null_elements) `= "keep"`
keeps keeps them under either value. `Validate()` checks the zero value as
it checks any other. Any other value fails the load.

### `go.optional_json_null`

Default: `value`

What a generated Go type reads JSON `null` as in an optional single
`Generic.JSON` field, a `*GenericJSON`.

`value` reads it as a pointer to `GenericJSON("null")`, apart from an
absent key, which is `nil`
([Null in an optional Generic.JSON](/superschematic/reference/json-scalars/#null-in-an-optional-genericjson)),
and the type writes it back as `null`.

`absent` reads it as `nil`, as `encoding/json` reads a null into a
pointer. The field's `omitempty` leaves `nil` out on write, so a document
with `"body": null` is written back without the key, as
[`rust.optional_json_null`](#rustoptional_json_null) `= "absent"` does for
the Rust types:

```toml
[go]
optional_json_null = "absent"
```

The field's type is the same under either value, and so is every other
shape of `Generic.JSON`: a required value, a list, a map. Under `absent`
a field with `@writeNull` reads null as `nil` and writes `nil` as `null`.
An input type's field is an `InputField`, which keeps null apart from absent
(`IsNull()`) under either value; its `To<Type>` conversion gives the
output type's field `nil` for null under `absent`. The key changes the
types module alone: the Go API router's body arguments and the Go SDK
keep the two apart, as the reference page says. Any other value fails the
load.

### `go.env_number_scalars`

Default: `parse`

How the Go env loader reads the variable of a number scalar, such as
`Generic.Int64`, `Generic.Float64` or a port. `parse` hands the text to
the types package's `Parse<Scalar>`, which the scalar library's parser
backs. `strconv` trims the text and reads it with Go's `strconv`: an
integer scalar with `ParseInt`, a float scalar with `ParseFloat`, which
also refuses a value that is not finite. `Validate` then checks the
scalar's rules, and the field's `Validate<T, { min, max }>` its range,
under either value. A text the loader cannot read fails
the load with `environment variable <NAME>: not a valid integer`, `not a
valid number` or `not a finite number`. Use `strconv` with a scalar
library whose types package has no `Parse` function for a number scalar.
Any other value fails the load.

### `go.orm_relation_filter_suffix`

Default: empty

Ends the name of the member of a Go ORM filter that keeps the rows whose
to-one relation points at a row another filter finds, such as
`OrderFilter.Customer *CustomerFilter`. Empty names the member after the
relation; `Where` names it `CustomerWhere`. The condition does not
change. The value holds ASCII letters and digits and starts with an
upper-case letter; any other value fails the load.

### `go.orm_default_selection`

Default: `all`

The fields the Go ORM reads of a relation that a read selects without a
nested selection, such as `OrderFields{Store: true}`. `all` reads the
target's `All()`, whose relations read their own `All()`, as deep as the
schema goes. `own` writes `<Type>Fields.Own()`, the type's columns with
each to-one relation as an id-only stub, and reads the target's `Own()`:
a default read is one level deep and sends one statement per relation.
An explicit nested selection keeps its depth under either value, and
under `own` it always reads the target's id, which the read matches the
rows by. Any other value fails the load.

### `go.orm_find_total`

Default: `unless_skipped`

When the Go ORM's `FindMany` counts the rows it matches, and what it
reads with no `Limit`. `unless_skipped` sends a `SELECT COUNT(*)` before
the read unless the options set `SkipCount`, whose total is then `-1`. A
read with no `Limit` reads the first 100 rows and reports nothing about
the rest.

`with_total` gives each `<Type>FindOptions`, a table's and a
projection's, the member `WithTotal bool`:

- `FindMany` sends the `COUNT(*)` only when `WithTotal` is set, with or
  without `SkipCount`. Without it, `FindMany` sends one statement, and
  its total is the number of rows it returns. `SkipCount` stays, so code
  that sets it compiles, and has no effect.
- A read with no `Limit` (zero or less) and no `WithTotal` reads
  `DefaultFindLimit + 1` rows. When more than `DefaultFindLimit` (100)
  match, it returns no rows and an error that wraps
  `ErrDefaultLimitExceeded` and names the type, before it reads any
  relation. A read that sets `Limit` reads that many. A read with
  `WithTotal` and no `Limit` returns the first 100 rows and the total of
  all of them.
- `ListVersions` and `ListAsOfBy<Field>ID` of a versioned table refuse
  the same way: with no `Limit`, more than 100 rows return
  `ErrDefaultLimitExceeded`.

The ORM package exports `DefaultFindLimit` and `ErrDefaultLimitExceeded`
under `with_total` only. The reads the generated code makes itself set a
`Limit` and do not read the total, so they behave the same under either
value. Any other value fails the load.

### `go.orm_uuid_in`

Default: `placeholders`

How a Go ORM filter's `In` and `NotIn` on a UUID column, a UUID field's
`UUIDFilter` or a to-one relation's `<Field>ID`, bind their ids on
Postgres. `placeholders` binds each id as a parameter of its own,
`column IN ($1, $2, ...)` and `(column IN (...)) IS NOT TRUE`, the
statements the TypeScript and Rust repositories send.

`array` binds the ids as one `uuid[]` parameter, `column =
ANY($1::uuid[])` and `(column = ANY($1::uuid[])) IS NOT TRUE`, so a
statement's parameters do not grow with the ids it filters by, and 200 ids
are one parameter. The ids bind as their text, which the statement casts,
so the parameter encodes over pgx's simple query protocol (a pool behind
PgBouncer, say) as well as the extended one:

```toml
[go]
orm_uuid_in = "array"
```

Both keep the same rows, a row whose column is null among those `NotIn`
keeps, and an empty or nil list adds no condition under either value.
Every other filter, and a repository on SQLite, binds as before. Any other
value fails the load.

### `go.orm_upserts`

Default: `on`

Whether the Go ORM's repositories have upserts. `on` gives each table's
repository, its interface and its no-op repository `UpsertOne`,
`UpsertOneResult` and `UpsertMany`, as the TypeScript and Rust
repositories have.

`off` leaves the three out of every table, on Postgres and on SQLite,
with the code only they run. An upsert is a large share of a repository's
code, so a big schema's ORM package compiles in markedly less time. A
project whose Go code calls no upsert, such as one whose code another
compiler's output shaped, sets it:

```toml
[go]
orm_upserts = "off"
```

Every other method, `CreateOne`, `CreateMany` and the updates among them,
is the same under either value. Code that calls an upsert fails to compile
under `off`. Any other value fails the load.

### `go.orm_find_page`

Default: `on`

Whether the Go ORM's repositories and projections have `FindPage`, the
read of a page after a key in a sort order. `on` gives each one, its
interface and its no-op repository `FindPage`, with
`Parse<Type>Sort`, which reads a sort as a page request writes it.

`off` leaves `FindPage` and `Parse<Type>Sort` out of every repository and
projection, on Postgres and SQLite, with the code only they run, so a big
schema's ORM package compiles in less time. The `<Type>Sort`,
`<Type>PageOptions`, `<Type>Page` and `<Type>PageKey` types stay, and
`FindMany`, with its `OrderBy`, `Limit` and `Offset`, is the same under
either value. A project whose Go code pages with `FindMany`, such as one
whose code another compiler's output shaped, sets it with
[`go.orm_upserts`](#goorm_upserts):

```toml
[go]
orm_upserts = "off"
orm_find_page = "off"
```

Code that calls `FindPage` fails to compile under `off`. Any other value
fails the load.

### `go.orm_query_package`

Default: `off`

Where the Go ORM's filters go. The Go compiler holds the whole of a
package in memory while it compiles it, so a big schema's ORM package can
need more memory than a small machine has. `on` writes `query.go` and
`search.go`, the filters, sorts and search helpers, to a package of their
own, `query/` in the ORM's module, with `exports.go`. The ORM's package
gets `query_aliases.go`: an alias of each exported type, constant and
variable of `query/`, and a function that calls each exported function.
Code that uses `<Type>Filter` and the other names of the ORM's package
compiles as it did. The repositories build each filter's SQL with
`FilterWhereClause` and `FilterConditions`, which `exports.go` adds.

A database keeps one package under `on` when the ORM's package must reach
inside its filters:

- its reads keep to an access scope, or it has encrypted fields: a filter
  carries the caller's scope or the keys, which only the ORM's package may
  set;
- it lists the `sqlite` dialect: the SQLite repositories add a method to
  each filter;
- its [`go.orm_find_page`](#goorm_find_page) is `on`: `FindPage` builds
  its terms from the page types of `query.go`;
- a table implements `Seats`: its seat filters read a user ID with the
  ORM's package's `ParseUserID`.

So one project-wide value fits databases that differ. Any other value
fails the load.

```toml
[go]
orm_find_page = "off"
orm_query_package = "on"
```

### `go.enum_text_methods`

Default: `off`

`on` gives a Go enum whose members' comments carry a `title:` or an
`action:` line the methods `Title()` and `Action()`. Each returns the
text after its key on the member's first such line, trimmed, or `""` for
a member without one, so code reads a member's words from the generated
enum and keeps no copy of them:

```ts
export enum UploadProblem {
  // title: The upload was refused
  // action: Pick a smaller file and try again.
  TOO_LARGE = "UP-001",
}
```

The key matches in any case. The member's comment keeps the lines. An
enum with no such line gets neither method. The member's `@title` tag
(D48) is a separate label, which the methods do not read. `off` writes
neither method. Any other value fails the load.

### `go.enums_package`

Default: `off`

`on` declares a schema's own enums in a second package of its Go types
module, `enums`, at `<module>/enums` (the file `enums/enums.go`). The
package holds each enum's type, its members and its methods, and imports
the standard library and the scalar library's `validation` package,
nothing else. It has no cgo, so a Go program that needs only a schema's
enums imports it and links no scalar archive:

```go
import orders "example.com/schemas/types/go/orders/enums"

const paid = string(orders.OrderStatus_Paid)
```

`enums.go` of the types package then declares each enum and each member
as an alias of the `enums` package's, so `types.OrderStatus` and
`enums.OrderStatus` are one type and code that names the enum through
the types package compiles unchanged:

```go
type OrderStatus = localenums.OrderStatus

const OrderStatus_Paid OrderStatus = localenums.OrderStatus_Paid
```

An enum the schema imports stays an alias of the dependency's types
package, which aliases the dependency's own `enums` package. The methods
[`go.enum_text_methods`](#goenum_text_methods) writes are methods of the
type, so they are in the `enums` package too. A schema with no enum of
its own gets no `enums` package, and `go.mod` does not change. A types
package that has no `scalars.go`, which is a schema of enums alone, also
takes `ValidationError` from the `validation` package and has no cgo
either.

The key needs a scalar library whose Go module has a `validation`
package, `<scalar_go_module>/validation`, that has no cgo and declares
`ValidationError`, and whose own `ValidationError` is an alias of it. An
enum's `Validate()` returns that type, and the types package's
validators take it. With a scalar library that has no such package the
generated module does not compile. A decoder's refusal of a string that
is not a member names the type `enums.OrderStatus`, where it names
`types.OrderStatus` without the key.

`off` declares the enums in `enums.go` of the types package and writes no
`enums` package. Any other value fails the load.

### `go.enum_json`

Default: `strict`

What a Go enum's JSON decoding takes. `strict` gives each enum an
`UnmarshalJSON` that refuses a string that is not one of its members, and
`""`, as the Rust, TypeScript and Python readers refuse it.

`lenient` writes no `UnmarshalJSON`, so `encoding/json` decodes the enum
as the string type it is: any JSON string is its value, `null` leaves it
as it was, and any other JSON value is the `*json.UnmarshalTypeError`
`encoding/json` gives a string type, naming the enum and the field. Code
that reads a retired or newer member, such as `"full_sync_only"`, decodes
it and maps it itself:

```go
var task types.Task
_ = json.Unmarshal([]byte(`{"stage":"full_sync_only"}`), &task)
// task.Stage == "full_sync_only"; task.Stage.IsValid() == false
```

The strict decoders, `FromJSON` and `FromYAML`, decode through
`encoding/json`, so they take the string too; they still refuse an
undeclared key. `Validate()` of a type that holds the enum still reports
a value that is not a member as `enum`, and an empty required one as
`required`. A generated Go route decodes a body, then validates it, so it
still refuses such a value, from `Validate` rather than from the decoder:
"validation failed" with `enum` at the value's path, also for a
`@strictJSON` input whose refusals
[`go_api.strict_input_refusals`](#go_apistrict_input_refusals) otherwise
gives as the decoder's.
`String()`, `IsValid()`, `Values()`, `Validate()`, `ValidateRequired()`
and the methods of [`go.enum_text_methods`](#goenum_text_methods) do not
change, and [`go.enums_package`](#goenums_package) writes its enums the
same way. A query or path argument is not JSON and does not change: the
route checks it against the enum's members. The Postgres ORM scans an
enum column without a decoder under either value; a JSON column, and
every row the SQLite ORM reads, decode through `encoding/json` and follow
the key.

What `lenient` gives up: a Go reader no longer refuses a value no other
language's reader takes, so a value Go decodes is not known to be a
member until it is validated. Any other value fails the load.

### `go.required_enum_omitzero`

Default: `on`

Whether a required enum field's `json` tag has `omitzero`. A required
enum that was never set holds the Go zero value `""`, which no reader
takes for a member. `on` leaves its key out instead of writing `""`, so Go
decodes what it encodes: an object nested in another one with its enums
unset, such as a related row read by id alone, survives the trip, and the
absent key decodes as the field's `@default` when it has one.

`off` tags a required enum with neither `omitzero` nor `omitempty`, so
`""` is written as `"stage":""`, and a tool that reads the tags, such as a
JSON schema reflector that takes `omitzero` for an optional field, sees
the field as required. So that Go still decodes what it encodes, the
enum's `UnmarshalJSON` then reads `""` as the unset value (under
`go.enum_json = "strict"`; `lenient` takes any string). It still refuses
any other string that is not a member, and `Validate()` reports `""` in a
required field as `required`, so a generated Go route answers a `""` with
`required` where `on` answers `enum`.

What `off` gives up: an unset required enum is written as `""`, which the
Rust, TypeScript and Python readers refuse, so a payload Go writes with
one fails to decode there. `""` is a value, not an absent key, so it does
not decode as the field's `@default`. The SQLite ORM writes a row
through its JSON, so its create binds `''` for an unset required enum
without a `@default`, as the Postgres ORM does, where `on` leaves the
column out; one with a `@default` binds the default under either value.
The optional enum, a list of enums and every other field keep their
tags. Any other value fails the load.

### `go.tagged_union_decode`

Default: `structural`

How a generated discriminated union's `<Union>Wrapper` picks its member
in `UnmarshalJSON`: a union whose members all mark the same field
`@internalMetadata`, with a default that names the member.

`structural` takes the member the discriminator names when the payload
reads under that member's types, each scalar field checked by its
scalar's validator, as the TypeScript, Rust and Python unions pick it. A
payload whose member holds a value its scalar's rules refuse, such as a
relative URL in a `Network.Url` field, a number past 2^53 in a
`Generic.Int64` field or a code an `Identity.Slug`'s pattern refuses,
reads as no member.

`tag` takes the member the discriminator names and decodes it with
`json.Unmarshal` into the member's type, as the member decodes on its
own: a scalar field is held to its Go type alone. The member's decode
error is the error, and a payload whose discriminator is absent, not a
string or names no member is refused as before, with `decode <Union>
union: no member reads the payload, whose <discriminator> is <value>`. A
type that holds the union, its strict decoder (`FromMapStrict`) among
them, decodes it the same way. `Validate` on the wrapper, and on a type
that holds the union, checks the member it holds, so it refuses such a
value with the member's errors at its fields' paths. A project whose Go
code another compiler's output shaped, and which decodes such values
through a union, sets it.

```toml
[go]
tagged_union_decode = "tag"
```

A union with no discriminator, and the structural predicate where it
reads a discriminated union another union's member holds, pick by the
predicate under either value; `go.union_member_pick` changes the first.
Any other value fails the load.

### `go.union_member_pick`

Default: `read`

How a generated union with no discriminator picks its member in its
wrapper's `UnmarshalJSON`. Such a union's members are told apart by the
payload's keys and by tags: a field two or more members fix with distinct
string or enum defaults, such as `kind: Default<Kind, Kind.NEW_MESSAGE>`
on a field that is not `@internalMetadata`. The candidates are the members
whose fields include every payload key and whose tag values the payload
does not contradict, then the members whose tags it allows.

`read` takes the first candidate the payload reads under: each required
field present and not null, at any depth, each field of its kind, its
scalars checked by their validators, as the TypeScript, Rust and Python
unions pick it. A payload that leaves out a required field of a nested
type reads as no member, and the route refuses the body with `decode
<Union> union: no member reads the payload`.

`decode` takes the first candidate the payload decodes into with
`json.Unmarshal`, as the member decodes on its own, so a payload that
leaves out required fields still picks its member, and the wrapper's
`Validate`, and a type's that holds the union, names each missing field at
its path. A payload no candidate decodes into, one whose tag no member
fixes and one that is no object are refused as before. A project whose Go
code another compiler's output shaped, and whose clients expect the
field-by-field refusal, sets it.

```toml
[go]
union_member_pick = "decode"
```

A discriminated union picks by `go.tagged_union_decode` under either
value. Any other value fails the load.

### `go.required_keys_method`

Default: `""`

An exported Go identifier names a method that each Go struct of the
types package gets: every object type (a table, a view, an embedded
struct) and every input type. The method returns the JSON keys that the
schema requires on the type and gives no `@default`, in field order:

```toml
[go]
required_keys_method = "RequiredKeys"
```

```go
// RequiredKeys lists the JSON keys the schema requires on Tenant
// and gives no @default, in field order (go.required_keys_method), for
// code that checks a payload for an absent or null required key.
func (*Tenant) RequiredKeys() []string {
	return []string{"createdAt", "name", "slug", "email", "metadata", "users", "_version"}
}
```

A field that is optional or `Nullable<T>` is not in the list, and
neither is a field with a `@default`, an `@internalMetadata` one among
them. A required `RequiredNull` field is in it. The row's `_version` of an
`@versioned` or `@optimistic` table is in it, last, as the struct holds
it. A field the type takes from a base class is in it, in the struct's
order. A type with no such key returns an empty slice. Code that
decodes a payload into a type, and must refuse a payload that leaves a
required key out or sets it to `null`, asks the value for the list
through an interface:

```go
type requiredKeys interface{ RequiredKeys() []string }

if typed, ok := any(value).(requiredKeys); ok {
	for _, key := range typed.RequiredKeys() {
		// refuse the payload when key is absent or null
	}
}
```

The list covers what the schema requires. It does not say which keys a
struct writes: a required enum field's tag carries `omitzero`, so a value
whose enum is unset writes no key for it. A check that reads the JSON
tags beside the list sees that. Unions, enums, `HistoryRecord` and the
structs in `behaviors.go` get no method. A type that the module aliases
from a dependency has its dependency's method.

The name may not be a method that the types already write on a struct
(`MarshalJSON`, `UnmarshalJSON`, `Validate`, `JSONFieldNames`,
`VariantFields`, `MaskSecrets`, `ToMap`, `FromMap`, `FromMapStrict`,
`FromJSON`, `FromJSONNonStrict`, `FromYAML`, `FromYAMLNonStrict`), and a
name that is not an exported Go identifier fails the load. A name that a
field's Go name, or an input type's `To<Output>` conversion, already
holds fails the build. Empty writes no method.

### `go.scalar_errors`

Default: `"rule"`

The error `Validate` reports for a value that breaks its scalar's own
length, pattern or range. `"rule"` is the core's (D14): the error names
the rule, as every other validator names it, and the scalar library's
verdict stands only for a value those rules accept:

```go
// "zoom.us/j/123" in an optional Network.DomainName field
errs["sourceDomain"] // [{Validator: "pattern", Message: "invalid format"}]
```

`"core"` reports the scalar library's own errors, with its text, whenever
its `Validate` refuses the value:

```toml
[go]
scalar_errors = "core"
```

```go
errs["sourceDomain"] // [{Validator: "pattern", Message: "pattern: input does not match pattern: zoom.us/j/123"}]
```

A value the library accepts and a rule refuses still gets the rule's
error, and a missing required value is `required` under either value.

`"both"` reports every error: the library's errors when its `Validate`
refuses the value, then the error of each rule the value breaks, in rule
order. Nothing replaces anything, so a caller that looks for either text
finds it:

```toml
[go]
scalar_errors = "both"
```

```go
errs["sourceDomain"] // [{Validator: "pattern", Message: "pattern: input does not match pattern: zoom.us/j/123"},
                     //  {Validator: "pattern", Message: "invalid format"}]
```

Under `"both"` a missing required value is `required` first, followed by
the error of any rule the empty value breaks, such as a `pattern` or a
`minLength`.

Only the scalar's `validate<Scalar>Value` function in `types.go`
changes; the other languages keep naming the rule. Any other value fails
the load.

### `[go.projection_capture]`

Default: unset

Two functions the Go types package of a DB schema writes, in
`projection_capture.go`, so a program can capture a snapshot of what a
`@projection` view serves without reading the view itself. A view is
listed when the only setting it reads is `setting`: it reads no other
required setting and no optional one. When `pool` is set, the view must
also be in that pool.

```toml
[go.projection_capture]
queries = "AccountCaptureQueries"
uuid_columns = "AccountUUIDColumns"
setting = "app.account_id"
pool = "scope"
```

- `queries` names a function that returns `map[string]string`: the
  relation a reader queries, such as `scope.notes`, mapped to the `SELECT`
  that the view's migration wraps. It reads the same tables, in the same
  source schema.
- `uuid_columns` names a function that returns `map[string][]string`: for
  each relation that `queries` lists, its columns whose Postgres type is
  `uuid`, in column order, or `nil` for a view without one. A field of a
  uuid scalar, or of a scalar that aliases one, is such a column. A list of
  them is `uuid[]` and is not.
- `setting` is the one setting a listed view reads, such as
  `app.account_id`.
- `pool` limits the list to the views of one pool. Leave it out to list
  the views of every pool.

Each call returns a new map. To capture a view, set the setting in a
transaction with `set_config(name, value, true)` and run its query. The
query returns the rows that the view serves under that value. A caller
can re-encode the uuid columns as the readers of the view see them.

The module writes the file only when at least one view is listed. Without
the table, or with `queries` empty, it writes neither function.
`queries`, `uuid_columns` and `setting` are set together: a table that
leaves one out fails the load. `queries` and `uuid_columns` are two
different exported Go identifiers. `setting` is two or more lowercase
identifiers joined by dots, and `pool` is one lowercase identifier. A
function name that a type, a union or an enum of the module already
declares fails the build.

## `[rust]`

Shapes of the generated Rust types and env loader. The defaults are the
core's output. A project whose hand-written Rust code another compiler's
output shaped sets these keys, so that code compiles and behaves the same.
Every schema of a build reads the same file, so a crate and the crates it
depends on agree. The keys are independent: each works without the others.

### `rust.limit_constants`

Default: `off`

`on` gives each Rust struct an associated constant for each limit a field
declares with `Validate<T, {...}>`: `<FIELD>_MIN_LENGTH`, `_MAX_LENGTH`,
`_MIN`, `_MAX`, `_LIST_MIN` and `_LIST_MAX`, such as
`Order::NOTES_MAX_LENGTH`. The value is the field's limit merged with its
scalar's, the larger minimum and the smaller maximum, as
[`go.limit_constants`](/superschematic/reference/naming/#golimit_constants) writes it. A length counts
Unicode code points.

| Limit | Type of the constant |
| --- | --- |
| `minLength`, `maxLength`, `listMin`, `listMax` | `usize` |
| `min`, `max`, a whole number on a field of a signed integer type, such as `Generic.Int64` | the field's integer type, `i64` |
| `min`, `max` otherwise | `f64` |

```rust
impl Order {
    /// The most code points of `notes`.
    pub const NOTES_MAX_LENGTH: usize = 2000;
    /// The smallest value of `quantity`.
    pub const QUANTITY_MIN: i64 = 1;
}
```

A crate that imports a dependency's type aliases the dependency crate's
struct, so the constants come with the alias.

It also writes `src/argument_limits.rs` in the types crate of a schema
whose operations declare limits on their arguments: one constant for each
limit an argument declares, re-exported from the crate's root. The name is
the operation's handler name in the router without `Handler`, then the
argument and the kind, in upper snake case: the `ids` argument of
`CatalogQueries.listItems`,
`Validate<Identity.UUID[], { listMin: 1; listMax: 100 }>`, gives
`CATALOG_LIST_ITEMS_IDS_LIST_MIN: usize = 1` and
`CATALOG_LIST_ITEMS_IDS_LIST_MAX: usize = 100`. The value is the
argument's own bound, the one the router checks. It is not merged with the
scalar's.

Two constants of one type with one name, such as the `listMax` of `a` and
the `max` of `aList`, fail the build, as two argument constants with one
name do. `off` writes none. Any other value fails the load.

### `rust.validate_methods`

Default: `off`

`on` gives each Rust struct and union `validate()`, which checks a typed
value and returns the rules it breaks by field path, and writes
`src/validation.rs`, which declares what it returns:

```rust
pub type ValidationErrors = BTreeMap<String, Vec<ValidationError>>;
```

`ValidationError` is the schema runtime crate's, with a `validator`, such
as `max`, and a `message`. The crate's root re-exports both names. The map
is empty when every rule holds:

```rust
let order: Order = serde_json::from_str(body)?;
let broken = order.validate();
if broken.contains_key("notes") { /* ... */ }
```

`validate()` checks the rules a field declares with `Validate<T, {...}>`,
also when `T` is a scalar: `min`, `max`, `minLength`, `maxLength`,
`pattern`, `listMin` and `listMax`. It checks a limit at the field's bound
merged with its scalar's, the bound `rust.limit_constants` writes, and
compares with the constant when that key is on. On a list or a map field
a value rule applies to each item or entry, and `listMin` and `listMax`
count the list's items or the map's entries; on a list of lists they
bound the outer list. It also calls `validate()` on each nested struct
and union, a dependency's among them.

A path is spelled as the validators of the JSON form spell it: `notes`,
`lines[0]` for a list's item, `labels.color` for a map's entry, and
`lines[0].sku` or `address.city` for a nested value's field.

It does not check what a decode already settles or what the validators of
the JSON form own: a required field's presence, a value's JSON type, an
enum's members, a scalar's own rules of another kind (a UUID's form), and
a decimal's digits or a vector's length. `validators::validate_<type>` and
`validators::parse_<type>` in `src/validators.rs` check those, and stay as
they are under either value.

A schema type, enum, union or scalar named `ValidationError` or
`ValidationErrors` fails the build under `on`: the crate's root exports
those names. `off` writes neither `validate()` nor the module. Any other
value fails the load.

### `rust.env_fragment_macros`

Default: `off`

`on` writes, in the Rust env loader (`src/config.rs`), an accessor macro
for each class the `@envVars` class takes fields from: one it `extends`,
or composes with `implements Trait<X>` or `Trait<Partial<X>>`. A crate
that several services share reads such a class's settings through a trait
of its own, and each service implements the trait with one line.

```ts
export abstract class WorkerEnv {
  WORKER_LABEL: Nullable<string>;
  WORKER_CONCURRENCY: Nullable<Default<number, 4>>;
}

@envVars
export abstract class BillingConfig extends WorkerEnv {
  SERVICE_NAME: string;
}
```

```rust
macro_rules! impl_worker_env {
    ($ty:ty : $trait:path) => {
        impl $trait for $ty {
            fn worker_label(&self) -> &str {
                &self.worker_label
            }
            fn worker_concurrency(&self) -> i64 {
                self.worker_concurrency
            }
        }
    };
}
```

The macro is named `impl_` and the class's name in snake case. It takes a
type and a trait, `impl_worker_env!(BillingConfig: WorkerEnvSource)`,
and implements the trait for the type with one method per field the class
declares. A method has the field's name in lower case, takes `&self`, and
returns `&str` for a `String` field and the value of an `i64`, an `f64`
or a `bool` field. The type is the config or an alias of it, and the
trait is any path the invoking crate can name: the macro names no crate.
A method the trait lacks, or one it has and the class lacks, does not
compile, so the trait cannot drift from the class.

A field belongs to the class that declares it. When `WorkerEnv` itself
extends `QueueEnv`, the config gets `impl_queue_env!` for `QueueEnv`'s
fields and `impl_worker_env!` for `WorkerEnv`'s own, and its own fields
get no macro. Two classes whose names are one in snake case fail the
build.

How a crate reaches the macro depends on where `config.rs` is:

- In a generated Rust API crate, the macro is exported
  (`#[macro_export]`) and the `config` module names it in public. A crate
  that depends on the API crate writes
  `shop_api::config::impl_worker_env!(EnvConfig: WorkerEnvSource);`. The
  config is then another crate's type, so Rust lets that crate implement
  only its own traits for it. To implement a trait of a third crate,
  invoke the macro on a struct of your own that derefs to the config: the
  methods read the fields through the deref.
- A schema with no operations has no crate around its `src/config.rs`.
  The crate that includes the file by `#[path]` invokes the macro by that
  module's path, `generated::impl_worker_env!(...)`, and no other crate
  can.

`off` writes no macro. Any other value fails the load.


### `rust.optional_json_null`

Default: `value`

What a generated Rust struct reads JSON `null` as in an optional single
`Generic.JSON` field, an `Option<serde_json::Value>`.

`value` reads it as `Some(Value::Null)`, apart from an absent key, which
is `None`
([Null in an optional Generic.JSON](/superschematic/reference/json-scalars/#null-in-an-optional-genericjson)),
and the struct writes it back as `null`.

`absent` reads it as `None`, as the scalar crate's adapter reads a null
into an `Option`. The field skips `None` on write, so a document with
`"body": null` is written back without the key. A project whose stored
documents, or digests over them, another compiler's Rust types wrote
sets it.

```toml
[rust]
optional_json_null = "absent"
```

The field's type is the same under either value, and so is every other
shape of `Generic.JSON`: a required value, a list, a map. A variant
field's wire field follows the key. The validators read a null and an
absent key alike under either value. The key changes the types crate
alone: the Rust API server's body arguments and the Rust SDK keep the
two apart, as the reference page says. Any other value fails the load.

### `rust.tagged_union_decode`

Default: `structural`

How a generated discriminated union picks its member: one whose members
all mark the same field `@internalMetadata`, whose value names the member.

`structural` takes the member the discriminator names when the payload
reads under that member's types, each scalar field checked by its scalar's
validator, as the Go, TypeScript and Python unions pick it. A payload whose
member holds a value its scalar's rules refuse, such as a relative URL in a
`Network.Url` field or a number past 2^53 in a `Generic.Int64` field, reads
as no member.

`tag` takes the member the discriminator names and decodes it with the
member's types, as the member's own `Deserialize` decodes it: a scalar
field is held to its Rust type alone, any string for a `Network.Url`, any
`i64` for a `Generic.Int64`. A serde error is the error, and a payload whose
discriminator is absent, not a string or names no member is refused as
before. The JSON validators (`validators::parse_<union>`) pick the same
member and report its errors at its fields' paths. A project whose Rust
code another compiler's output shaped, and which decodes such values
through a union, sets it.

```toml
[rust]
tagged_union_decode = "tag"
```

A union with no discriminator picks its member by the structural predicate
under either value. Any other value fails the load.

### `rust.dev_codegen_backend`

Default: `llvm`

The codegen backend `superschematic stack dev` builds the environment's
Rust servers, jobs and workers with, when neither its `--rust-codegen`
flag nor `SUPERSCHEMATIC_RUST_CODEGEN` names one. `llvm` builds each
crate with `cargo build --release --locked`. `cranelift` builds it in the
dev profile with nightly's `rustc_codegen_cranelift`, which compiles
faster and runs slower: `cargo +<nightly> build --locked`, the nightly
the release pins (`nightly-2026-12-01`, or `RUST_CRANELIFT_TOOLCHAIN`),
into `target-cranelift/` beside the release builds' directory, with the
crypto, bigint and SIMD crates the lockfile holds kept on LLVM. Install
that nightly and its `rustc-codegen-cranelift-preview` component first.
The key changes no image, Dockerfile or release build, which stay on
stable LLVM.

```toml
[rust]
dev_codegen_backend = "cranelift"
```

Any other value fails the load.

### `rust.version_field`

Default: `on`

Whether the Rust struct of an `@versioned` or `@optimistic` table carries
the row's version: `pub version: i64` under the JSON key `_version`,
which reads as `0` when the key is absent and is always written, as the
Go and TypeScript types hold it.

`off` leaves the field out of the struct, so the struct writes no
`_version` and reads one as any key it does not declare: it ignores it,
and refuses it when the table is `@denyUnknownFields` or `@strictJSON`.
The rest of the types crate follows the struct:

- its serde and its streaming reader have no `_version`;
- the validators in `src/validators.rs` neither check `_version` nor
  list it among the type's keys, so a `parse_<type>` that refuses
  undeclared keys refuses it;
- a version graph's facade reads no column into the field.

The repositories' row types, `<Type>Row` in `src/orm.rs`, keep `version`:
a fenced write (`WriteOptions::expected_version`) reads it, and a
`<Type>Filter` filters on it. `HistoryRecord<T>` keeps its own `version`,
and its `value` reads a `_version` as the struct does. The Rust API
server and the Rust SDK read and write the types crate's structs, so
under `off` they write no `_version` either. The key does not change the
Go, TypeScript or Python types. A project whose stored documents, or
answers built from them, another compiler's Rust types wrote without the
key sets it.

```toml
[rust]
version_field = "off"
```

Any other value fails the load.
## `[go_api]`

How the generated Go API routers answer a request they refuse, and the
symbols they write beside the routes. Every key defaults to the core's
router. A project whose clients and hand-written handlers know the answers
of another router sets these keys, so that the generated router answers
each request as that router did. The TypeScript and Rust routers do not
read the table; the Rust router reads [`[rust_api]`](#rust_api). A text
value that holds a line break, a NUL, a quote or a backslash fails the
load.

### `go_api.validation_error_code`

Default: empty

The code of the validation problem the router sends for a path, query or
filter value that breaks a rule. Empty, the router passes no code and the
runtime sends its own, `bad_request`.

### `go_api.path_param_error`

Default: `{name} must be percent-encoded UTF-8`

The detail of the 400 the router sends for a path parameter that does not
percent-decode to UTF-8. `{name}` is the parameter's name.

### `[go_api.validator_names]`

Default: empty

Renames the validators of a route's own checks of its path and query
values: `min`, `max`, `minLength`, `maxLength`, `pattern`, and the bounds
of a query list, `listMin` and `listMax`. Each key is the core's name and
its value the name the route sends. A validator the table does not list
keeps the core's name. A body's rules are its input type's, and keep
their names. A key that names another validator, or an empty name, fails
the load.

```toml
[go_api.validator_names]
minLength = "min_length"
listMax = "list_max"
```

### `go_api.undeclared_input_keys`

Default: `refuse`

`refuse` refuses an input body with a top-level key its type does not
declare, as every generated server does. `keep` passes the key on to the
type's decoder, which ignores it or, for a key in another case, reads it
into the field it matches, as `encoding/json` does. A closed type,
`@strictJSON` or `@denyUnknownFields`, is refused under either value, and
the keys of an `@allowUnknownFields` type, or of a webhook's input, are
dropped under either value. Any other value fails the load.

### `go_api.input_trailing_data`

Default: `refuse`

`refuse` reads the whole input body and refuses one with anything after
its JSON value. `ignore` reads the first JSON value, as a `json.Decoder`
reads it, and leaves the rest of the body unread: trailing data and a
second value are not refused, and a read error after the first value is
not seen. Any other value fails the load.

### `go_api.optional_input_empty_body`

Default: `refuse`

`refuse` refuses an empty input body, or one of white space alone, as for
any input. `object` reads the empty body of an input the operation does
not require as the empty object `{}`, which the input type then decodes
and validates. A required input's empty body is refused under either
value, and a multipart route reads no input from an empty JSON body under
either value. Any other value fails the load.

### `go_api.strict_input_refusals`

Default: `route`

`route` refuses a `@strictJSON` input's undeclared key with the problem of
every generated server, and a string an enum lacks as an `enum` field
error at its path. `decoder` makes each refusal the type's decoder's: the
route names the type to the runtime (`bodyargs.StrictType`), which names
it in `details.type` of the refusal of an undeclared key, and a string an
enum lacks does not match the declared type. A runtime with its own
answers words them from the type's name. An open type's answers do not
change. Any other value fails the load.

### `go_api.app_error_context`

Default: `false`

`true` makes `RespondAppError` take the request's context after the
writer, `RespondAppError(w, ctx, logger, err)`, and pass it to the
runtime's `apperror.Respond` as its second argument. Every call the router
writes passes `r.Context()`. It is for a runtime that answers a request the
client canceled, or whose deadline passed, from that context.
superschematic's runtime takes no context, so a project sets the key only
with a runtime whose `Respond` does.

### `go_api.manual_route_constants`

Default: `false`

`true` makes `routes.go` write, for each `@manualRouteRegistration`
operation, its method and full path, and the rate limit, the name of its
rate limit counter, the body limit and the timeout it declares, as
constants: `<Handler>Method`, `<Handler>Path`,
`<Handler>RequestsPerMinute`, `<Handler>RateLimitBucket`,
`<Handler>BodyLimitMegabytes` and `<Handler>TimeoutSeconds`. A server that
mounts the route itself reads them rather than typing them again. A
constant of a limit is written only when the operation declares it.

### `go_api.body_arguments`

Default: `values`

How a route reads the arguments of an operation without an input type
from its JSON body. `values` decodes each argument from its own JSON value
and checks the argument's rules, every failure at its path. `struct` reads
the body's first JSON value, the null as `{}`, and decodes it into one
struct with each argument's type's decoder, so a value the decoder refuses
is a decode refusal. It then checks each argument with its type's own
`Validate`, `ValidateRequired` for a required argument, and answers the
first that fails, at its name. The argument's own rules are not checked
under `struct`. A route with a union argument reads it as `values` says.
Any other value fails the load.

### `go_api.query_param_list_empty_item`

Default: empty

The detail of the 400 the router sends for a list of a `@query` parameter
that holds an empty item, `?ids=` or `?ids=a,,b`. `{name}` is the
parameter's name. Empty, the route drops an empty item, and a list of no
item is absent. A list argument of a GET operation drops its empty items
under either value.

### `go_api.file_upload_type`

Default: empty

A type of the scalar Go module that the API's `FileUploadData` aliases,
for a scalar library that ships the uploaded file's type, so that the
implementation and the scalar library pass one type. The type has the
fields `FileUploadData` has (`Filename`, `ContentType`, `Size`, `Data`,
`Closer`, `Width`, `Height`) and its methods (`Close`, `ReadAllBytes`,
`ResetReader`). Empty, the API defines `FileUploadData` itself. A value
that is not an exported Go identifier fails the load.

## `[rust_api]`

How the generated Rust API routers read a request's input. Every key
defaults to the core's router. A project whose clients and hand-written
handlers know the answers of another router sets these keys, so that the
generated router answers each request as that router did. The Go router
reads [`[go_api]`](#go_api), and the TypeScript router reads neither
table.

### `rust_api.undeclared_input_keys`

Default: `refuse`

`refuse` refuses an input body with a top-level key its type does not
declare, as every generated server does. `keep` parses the input with such
keys allowed and passes them on to the type's decoder, serde's, which
ignores them: the implementation receives the declared fields, checked by
the type's rules as under `refuse`. A closed type, `@strictJSON` or
`@denyUnknownFields`, is refused under either value, and an
`@allowUnknownFields` type, or a webhook's input, takes such keys under
either value. Any other value fails the load.
## `[typescript]`

Shapes of the generated TypeScript packages. The defaults are the core's
output. A project whose hand-written TypeScript code another compiler's
output shaped sets these keys, so that code compiles.

### `typescript.limit_constants`

Default: `off`

`on` writes, after each type in `types/types.ts`, the constant
`<Type>Limits`: an object with an entry for each field that declares a
limit with `Validate<T, {...}>`, which holds each limit the field
declares (`minLength`, `maxLength`, `min`, `max`, `listMin`, `listMax`):

```ts
export const OrderLimits = {
  notes: { maxLength: 2000 },
  lines: { listMin: 1, listMax: 50 },
} as const satisfies { readonly [K in keyof Order]?: FieldLimits };
```

The value is the bound `validate<Type>` checks: the field's limit merged
with its scalar's, the larger minimum and the smaller maximum, the bound
[`go.limit_constants`](#golimit_constants) writes for Go. A length counts
Unicode code points, so compare it with `[...value].length`, not
`value.length`. A type none of whose fields declares a limit has no
constant. `types/types.ts` also declares the `FieldLimits` interface each
entry satisfies, and a package that aliases a dependency's type aliases
its `<Type>Limits` beside it. `./types` and the package's root export
them.

It also writes `<Namespace><Operation>ArgumentLimits` for each operation
whose arguments declare limits with `Validate<T, {...}>`, with an entry
per argument. The name is the operation's handler name in the router
without `Handler`: the `ids` argument of `CatalogQueries.listItems`,
`Validate<Identity.UUID[], { listMin: 1; listMax: 100 }>`, gives
`CatalogListItemsArgumentLimits.ids.listMax`, which is `100`. The value is
the argument's own bound, the one the router checks. It is not merged with
the scalar's.

A constant with the name of a type, an enum, a union or another constant,
or a schema that declares `FieldLimits` itself, fails the build. `off`
writes none. Any other value fails the load.

### `typescript.union_validator_modules`

Default: `off`

The core writes every union's `parse<Union>FromJSON`, `validate<Union>`
and `parse<Union>Json` in `validators/unions.ts`, which `./validators`
exports. `on` also writes `validators/types/<union>.ts` for each union,
named by the union's name in lower case as a type's module is, which
exports the union's functions from `validators/unions.ts`, a variant
union's `validate<Union>By` and `parse<Union>FromJSONBy` among them, and
lists it in `validators/types/index.ts`. An import by the path of a module
of the union's own then resolves through the package's
`./validators/types/*` export:

```ts
import { parsePaymentFromJSON } from '@schemas/shop-db-types/validators/types/payment';
```

The functions are the ones `./validators` exports, and
`validators/unions.ts` is the same file under either value. A union whose
module would take the file of a type's module, or of the directory's
index, fails the build. `off` writes none. Any other value fails the
load.

### `typescript.enum_text_constants`

Default: `off`

`on` writes, after a TypeScript enum whose members' comments carry a
`title:` or an `action:` line, the constant `<Enum>Text` in
`types/enums.ts`: each member's two lines, `""` for a line a member
lacks. It is the text
[`go.enum_text_methods`](#goenum_text_methods) gives a Go enum as
`Title()` and `Action()`, so the words a person reads for an error code
have one source in both languages.

```ts
export const UploadErrorText: Readonly<Record<UploadError, { readonly title: string; readonly action: string }>> = {
  [UploadError.TOO_LARGE]: { title: "The upload was refused", action: "Pick a smaller file and try again." },
  [UploadError.UNKNOWN]: { title: "", action: "" },
};
```

The comments keep the lines. An enum none of whose members carries a line
has no constant, and neither has an enum a package aliases from a
dependency: import its text from the package that declares it. A constant
with the name of a type, an enum or a union fails the build. `off` writes
none. Any other value fails the load.

### `typescript.sdk_operation_permissions`

Default: `off`

`on` writes `permissions.ts` in a TypeScript SDK, which its `package.json`
exports as `./permissions`: `operationPermissions`, the permissions each
operation's route requires
([`@requirePermission`](/superschematic/guides/auth-and-permissions/)),
keyed by the operation's tool name, its namespace and method joined by a
dot, and `OperationName`, the type of its keys.

```ts
import { operationPermissions } from '@schemas/shop-orders-sdk/permissions';

const canPlace = operationPermissions['orders.placeOrder'].some((p) => held.has(p));
```

A caller holding any one of an operation's permissions is admitted, and
an empty list means the route checks none. A client reads it to offer a
control only when the route would admit the call. The module imports
nothing, so reading it does not load the SDK. `off` writes no file, and a
build removes the one a build with `on` left. Any other value fails the
load.

### `typescript.sdk_decode_in_place`

Default: `off`

What a TypeScript SDK method answers with when its types package parses
the response's type. `off` answers with the object
`parse<Type>FromJSON` builds, a new one. `on` copies that object's fields
onto the payload the client's `responseInterceptor` saw, the envelope's
`data`, and answers with the payload itself:

```toml
[typescript]
sdk_decode_in_place = "on"
```

```ts
const timings = new WeakMap<object, ServerTiming[]>();
const sdk = new ShopOrdersSDK({
  baseUrl,
  responseInterceptor: (response) => {
    timings.set(response.data.data, parseServerTiming(response.headers));
    return response;
  },
});

const order = await sdk.orders.getOrder(id);
timings.get(order); // the Server-Timing of the response that answered it
```

A list, a list of lists, a map and a map of lists keep their arrays and
objects, each element decoded in place the same way; a page keeps its
items, in a page object of its own. A response that is not an object,
such as a union member that parses to a string, is answered as parsed.
`client.ts` exports the decoders, `decodePayload`, `decodePayloads`,
`decodePayloadRows` and `decodePayloadMap`. Any other value fails the
load.

### `typescript.hono_version`

Default: empty

The version of Hono that a generated TypeScript API package names as its
peer and development dependency and in its README, and that a generated
TypeScript server depends on. Empty names the version the core is checked
against, the one the HTTP runtime's own `package.json` names. A project
whose workspace pins another release sets it, so the workspace installs
one Hono: two versions of Hono in one program do not share their types,
and a router built with one does not mount on an app of the other.

```toml
[typescript]
hono_version = "4.13.22"
```

The HTTP runtime the project names
([`http_runtime_npm_package`](#http_runtime_npm_package)) must accept the
version as its peer. The value is a release version, three numbers joined
by dots. A range, a tag or a prerelease fails the load.

### `typescript.yaml_package`

Default: `js-yaml`

The npm package that the `parse<Type>Yaml` and `parse<Type>YamlNonStrict`
functions of a generated types package read YAML with: `js-yaml` or
`yaml`.

With `js-yaml` each type's validator module imports js-yaml's `load`, and
the package depends on `js-yaml` and `@types/js-yaml`.

With `yaml` the package writes `validators/yaml.ts`, which exports
`loadYaml`, a reader over the `yaml` package. Each type's validator module
imports it, and the package depends on `yaml` in place of the other two. A
project whose programs already carry `yaml` sets it, so they install and
bundle one YAML library.

```toml
[typescript]
yaml_package = "yaml"
```

The reader's options and its number rules give the values js-yaml 4's
`load` gives:

| Input | Value under either package |
| --- | --- |
| `yes`, `no`, `on`, `off`, `y`, `n` | a string (YAML 1.2 core scalars), also under a `%YAML 1.1` directive |
| `~`, `null`, `Null`, `NULL`, no value | `null` |
| `017`, `0o17`, `0x1F`, `0b11`, `1e3` | 17, 15, 31, 3, 1000 |
| `1_000`, `1_0.5` | 1000, 10.5: a number takes `_` between its digits |
| `1:20`, `-.5`, `1_` | a string |
| The merge key `<<`, with one alias or a list | merged |
| A plain timestamp: `2024-03-09`, `2024-03-09T10:11:12Z`, a space for the `T`, an offset, a fraction | a `Date`; a fraction is cut to milliseconds, and no zone is UTC |
| `2024-3-9` | a string |
| A duplicate key, an unknown tag, more than one document | an error |

These read differently:

- An empty document reads as `null`, where js-yaml gives `undefined`.
  `parse<Type>Yaml` refuses both as not an object.
- A value tagged `!!set`, `!!omap` or `!!pairs` has the `yaml` package's
  form: a `Set`, a `Map` and a list of one-key objects.
- `!!null` on text that is no null reads as `null`, where js-yaml refuses
  it.
- A key that is null or a collection has the `yaml` package's text: `""`
  for a null key, where js-yaml gives `"null"`.

`validators/yaml.ts` imports no types from `yaml`, so a consumer that
resolves the package without its declarations can declare the module and
the file still type-checks. Any other value of the key fails the load.

The schema runtime's TypeScript package (`runtime/schema/typescript`)
reads YAML with `js-yaml` under either value.

### `typescript.tagged_union_decode`

Default: `structural`

How a generated discriminated union's `parse<Union>FromJSON`,
`validate<Union>` and `apply<Union>Defaults` pick its member: a union
whose members all mark the same field `@internalMetadata`, with a default
that names the member.

`structural` takes the member the discriminator names when the payload
reads under that member's types, each scalar field checked by its
scalar's validator, as the Go, Rust and Python unions pick it. A payload
whose member holds a value its scalar's rules refuse, such as a relative
URL in a `Network.Url` field, a number past 2^53 in a `Generic.Int64`
field or a code an `Identity.Slug`'s pattern refuses, reads as no member.

`tag` takes the member the discriminator names, by `<Union>Tags` in
`validators/unions.ts`, and reads it with the member's
`parse<Member>FromJSON`, as the member reads on its own. A payload whose
discriminator is absent, not a string or names no member reads as no
member, as before. `validate<Union>`, and a type's `validate<Type>` and
`parse<Type>Json` that run it on a union field, validate the same member
by its own validator, so they refuse such a value with the member's
errors at its fields' paths. A project whose TypeScript code another
compiler's output shaped, and which reads such values through a union,
sets it.

```toml
[typescript]
tagged_union_decode = "tag"
```

A union with no discriminator, and the structural predicate where it
reads a discriminated union another union's member holds, pick by the
predicate under either value. Any other value fails the load.

### `typescript.unknown_union_member`

Default: `throw`

What a generated `parse<Union>FromJSON` does with a value no member of
the union reads: an object no member reads (a discriminated union's
unknown discriminator among them), or a value that is not an object.
`null` and `undefined` are returned as they are under either value.

`throw` throws `ParseError` with the reason `does not match the declared
type`, as the Go and Rust decoders refuse the value. `validate<Union>`
leaves such a value to the parser: it validates.

`pass_through` returns the value as it is, typed as the union, so a
client reads a payload that holds a member a newer server added. A type's
`parse<Type>FromJSON` keeps such a value as it is in a union field, a list
and a map. `validate<Union>` refuses it with one error at `$`, the value
itself:

```json
{ "$": [{ "validator": "union", "message": "matches no member of Feed" }] }
```

A type's `validate<Type>` nests that under the field's path (`feed.$`,
`feeds[1].$`), so `parse<Union>Json` and a type's `parse<Type>Json`, and a
`@strictJSON` type's `parse<Type>FromJSON`, which runs it, refuse the
value with `validation failed`.

```toml
[typescript]
unknown_union_member = "pass_through"
```

With [`typescript.tagged_union_decode`](#typescripttagged_union_decode)
`= "tag"`, a payload whose discriminator names no member passes through
too. Any other value fails the load.

### `typescript.json_list_null_elements`

Default: `refuse`

What generated TypeScript validators do with an explicit `null` element in
a list of `Generic.JSON` values (`GenericJSON[]` or `GenericJSON[][]`), or
of any scalar whose `json_schema` mapping is `any`.

`refuse` is the core's rule: a list element is never null, so validation
reports a `"required"` error at the element's index (`items[1]`).

`keep` accepts explicit `null` elements and preserves their positions in
both optional and required `Generic.JSON` lists:

```toml
[typescript]
json_list_null_elements = "keep"
```

A required list field itself still cannot be `null`, an `undefined`
element is still refused as `"required"`, a `null` inner list in a list of
lists is still refused, non-JSON values (such as `NaN`) are still
rejected, and lists of any other scalar or type still refuse `null`
elements. Use the same setting as
[`go.json_list_null_elements`](#gojson_list_null_elements) when Go and
TypeScript read the same contract. Any other value fails the load.

## `[python]`

Shapes of the generated Python types package. The defaults are the core's
output. A project whose hand-written Python code another compiler's output
shaped sets these keys, so that code runs the same.

### `python.tagged_union_decode`

Default: `structural`

How a model's field that holds a discriminated union picks its member: a
union whose members all mark the same field `@internalMetadata`, with a
default that names the member. The union's alias in `unions.py` is
`Annotated[Union[...], Field(discriminator=...)]` under either value, and
each member's discriminator field is a `Literal` of its value.

`structural` gives each such field a `mode="before"` validator that calls
`read_union_field`: it takes the member the discriminator names when the
payload reads under that member's types, each scalar field checked by its
scalar's validator, as the Go, TypeScript and Rust unions pick it, and
builds the member with `from_dict_non_strict`. A payload whose member holds
a value its scalar's rules refuse, such as a NaN or an infinity in a
number field, reads as no member, and the caller's `extra` and `context`
do not reach the member.

`tag` gives such a field no validator: pydantic takes the member the
discriminator names and validates it under the caller's settings, so
`Outer.model_validate(data, strict=False, extra="forbid")` refuses a key
the member does not declare, and a NaN in the member's integer field is
the member's own `finite_number` error. A discriminator that is absent or
names no member is refused as `union_tag_not_found` or
`union_tag_invalid`. A field that holds the union in a list, in a map, or
as an optional field reads the same way, and so does one that holds a
discriminated union another package declares. `unions.read_union_value`,
which the Python SDK reads a union with, takes the member a discriminated
union's discriminator names and validates it with `model_validate`, under
the `strict`, `extra` and `context` its caller passes (non-strict by
default); a pydantic `ValidationError`, a `ValueError`, carries the
member's errors. A project whose Python code another compiler's output
shaped, and which validates such values with its own settings, sets it.

```toml
[python]
tagged_union_decode = "tag"
```

A union with no discriminator, and the structural predicate where it reads
a discriminated union another union's member holds, pick by the predicate
under either value. Any other value fails the load.

### `python.version_field`

Default: `on`

Whether the model of a `@versioned` or `@optimistic` table holds the row
version: `version_: int`, by the wire name `_version`, `0` when a payload
leaves it out, as the Go, TypeScript and Rust types hold it.

`off` leaves the field out of the model, so `model_fields`, `to_dict`,
`to_json` and `validate_all` know no `_version`. A payload's `_version` is
then a key the model does not declare: the model's `extra='ignore'` drops
it, so a row the store wrote, a `HistoryRecord[<Table>]`'s value among
them, still reads, and writes back without it. The model of a
`@strictJSON` table, whose `extra='forbid'` refuses an undeclared key,
drops `_version` before it validates and refuses any other. The typed
facade of a version graph (`versiongraph_<name>.py`) maps no field to the
version column, so the values it reads hold no version; its writes take
the ref's version as before. A table that declares a `_version` field of
its own keeps it. `HistoryRecord.version`, the version a history record
captured, stays under either value. A project whose Python code another
compiler's output shaped, and which lists every field a model holds, sets
it.

```toml
[python]
version_field = "off"
```

Any other value fails the load.

### `python.finite_bounded_numbers`

Default: `off`

Whether a model's `validate_all` refuses NaN and infinity in a field with a
`min` or `max` rule. Python's `json` module reads `NaN` and `Infinity`,
which the Go and TypeScript decoders refuse, and NaN compares false against
either bound, so under `off` a NaN passes both. `on` adds the error code
`finite`, message `must be a finite number`, at the field, or at each list
entry (`field[i]`, `field[i][j]`) that is not finite, before the field's
own rules, which still run: infinity past a `max` is `finite` and `max`.

```toml
[python]
finite_bounded_numbers = "on"
```

Any other value fails the load.

### `python.required_json_null`

Default: `missing`

What `None` means in a required field of a scalar that holds any JSON
value (`Generic.JSON`), not a list or a map of them. `missing` reads `None`
as an absent value: `validate_all` reports `required field`. `value` reads
it as JSON null, a value like any other: `validate_all` checks it as the
scalar's type and reports no required error, and the field's own rules run
only on a value that is not `None`. It is the Python counterpart of
`tool_any_json_null`.

```toml
[python]
required_json_null = "value"
```

Any other value fails the load.

### `python.sdk_response_errors`

Default: `sdk`

What the Python SDK raises when a response value does not read as its
output type. `sdk` raises `SDKError`, `SDK contract error: response <path>
is not a valid <type>: <error>`, chained from the reader's error. `reader`
raises the reader's own error unchanged: pydantic's `ValidationError` from
a model's `from_dict_non_strict`, whose `errors()` a caller can read
(`extra_forbidden` among them). Data that is not the list or map the
operation answers still raises `SDKError` under either value.

```toml
[python]
sdk_response_errors = "reader"
```

Any other value fails the load.

### `python.json_scalar_parse`

Default: `always`

Which JSON object and array scalars' values the generated wrapper hands
the scalar library's parse: `Generic.StringMap`, `Embedding.Vector`, a
project's `json_schema` object scalar. `always` hands it every such value
as JSON text and decodes the canonical text it returns, which may reorder
an object's keys. `declared` hands it only the value of a scalar whose
catalog row declares a parse (`Generic.StringMap`, `Geo.Location`): another
scalar's wrapper reads a string as JSON text and keeps the value as it is,
its object keys in their order, and the module does not import that
scalar's parse.

```toml
[python]
json_scalar_parse = "declared"
```

Any other value fails the load.

## `[tasks.sections.<name>]`

Registers a task section as data (D203). A section is a part of a Tasks
service's task file that one forge owns and reads: its tiers and
triggers, and each task's tier and timeout. The core checks each part
against the section's schema and copies it into the file under
`sections.<name>`. A forge with no extension registers its section
here. [Sections](/superschematic/guides/tasks/#sections-what-a-forge-owns)
is the guide.

```toml
[tasks.sections.forge]
file = "forge/file.schema.json"
task = "forge/task.schema.json"
```

| Key | Meaning |
| --- | --- |
| `file` | the JSON Schema of the section's part that belongs to the file, which `@tasks` holds |
| `task` | the JSON Schema of the section's part of one task, which `@task` holds |

Each is a JSON Schema file's path, relative to the schemas root and
slash-separated. A section gives one or both. A name is lowercase words
joined by hyphens, and not `github`, which the core registers for its
[github renderer](/superschematic/guides/tasks/#run-the-tasks-on-github-actions). The schemas' bytes are part of the build cache's key,
so a change to one rebuilds a Tasks service.

A rule a JSON Schema cannot say is the forge's to check when it reads
the file. An extension that registers the section in Go adds a `Verify`
for such rules; a name both register is refused.

## `[extension.<name>]`

Undecoded tables handed to the extension whose `Name()` matches
`<name>`. The core rejects no keys here; the extension does. A table for
an extension the binary does not link is ignored at load and unused.

acme reads `[extension.acme]` for a region string. See
[write an extension](/superschematic/extending/write-an-extension/).

Of the official extensions,
[`keyauth`](/superschematic/guides/keyauth/#1-enable-keyauth-in-superschematictoml),
[`oidc`](/superschematic/guides/oidc/#1-enable-oidc-in-superschematictoml),
[`lake`](/superschematic/guides/lake/#1-enable-it) and
[`topcoat`](/superschematic/guides/topcoat/) read a table here; `keyauth`,
`oidc` and `lake` refuse a key they do not know.
