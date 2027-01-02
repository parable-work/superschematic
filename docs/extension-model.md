# Extension model

This is the design of the extension seam as it is built in this repository:
what an extension can register, how a binary assembles the registry, where
extension data lives in the IR, how the loader and the generators consult
the registry, and which tests prove that an extension needs no core edit.

Two pages walk the same surfaces with code, and this document does not
repeat them:

- The [write an extension](https://parable-work.github.io/superschematic/extending/write-an-extension/)
  guide (source: `docs/src/content/docs/extending/write-an-extension.md`).
- `examples/acme-schematic/README.md`, which walks every file of the
  example extension.

Source comments cite this document by section number ("docs/extension-model.md
section 8.2"). Keep the numbers stable: add a section at the end of its group
rather than renumbering. When this document and the code disagree, the code
is right and this document is the defect. Section 11 lists the places where
the code does less than the model implies.

## 1. What an extension is

An extension is a Go value that implements `registry.Extension`:

```go
type Extension interface {
    Name() string
    Register(r *Registry) error
}
```

A binary links extensions at compile time by passing them to `cli.New`
(section 3.9). There are no plugins, no extension processes and no
configuration that turns a linked extension off: every extension a binary
links is active for every command it runs.

`Register` adds specs to the registry. The surfaces:

| Surface | Registered with | Section |
| --- | --- | --- |
| Schema kind | `RegisterKind(KindSpec)` | 3.3 |
| Decorator | `RegisterDecorator(DecoratorSpec)` | 3.4 |
| Sidecar document | `RegisterDocument(DocumentSpec)` | 3.5 |
| Generator | `RegisterGenerator(GeneratorSpec)` | 3.6 |
| Auth provider | `RegisterAuthProvider(AuthProvider)` | 3.7, 8 |
| Build-all hook | `RegisterBuildAllHook(BuildAllHook)` | 3.8 |
| Subcommand | `cli.CommandProvider` on the extension value | 3.9 |
| Scalar catalog | `RegisterScalars(owner, ScalarCatalog)` | 3.10 |
| Configuration | `[extension.<name>]` in `superschematic.toml` | 3.11 |
| Check | `RegisterCheck(CheckSpec)` | 3.12 |
| OpenAPI hook | `RegisterOpenAPIHook(OpenAPIHook)` | 3.13 |
| Tool hook | `RegisterToolHook(ToolHook)` | 3.14 |
| MCP tool invocation policy | `RegisterToolInvocationPolicy(ToolInvocationPolicy)` | 3.15 |
| Behavior | `RegisterBehavior(BehaviorSpec)` | 3.16 |
| Principal `@rateLimit` key | `RegisterRateLimitKey(RateLimitKey)` | D131 |
| Answer to an input type's decode refusal | `RegisterInputDecodeAnswer(InputDecodeAnswer)` | 3.10 |
| Runtime feature that needs a provider | `RegisterRuntimeFeature(RuntimeFeature)` | 13 |
| Task input resolver | `RegisterTaskResolver(TaskResolverSpec)` | 3.17 |
| Task section | `RegisterTaskSection(TaskSectionSpec)` | 3.18 |

`Name()` is the key of everything the extension owns: the `Extension` field
of each spec it registers, the `extensions.<name>` slot on IR nodes
(section 4), the `[extension.<name>]` table of the naming file and the
prefix of its behaviors' names (section 3.16). It may not contain a dot.

An extension cannot:

- add an authoring form, a class shape or a type wrapper. The TypeScript
  walker, the JSON and YAML readers and the wrapper table belong to the core
  (section 6.2);
- replace a core kind, decorator, generator or provider. Every `Register*`
  call rejects a duplicate key;
- change the `KindSpec` of a kind it did not register: its `Verify`, its
  pipeline or its import rules. A generator it registers can still run on
  that kind (section 3.6), and a check it registers can still verify it
  (section 3.12);
- change the content of a core template, except through the auth snippet
  hook points (section 8.1). The OpenAPI and tool hooks (sections 3.13
  and 3.14) edit documents the core has built, not its templates.

## 2. Goals and limits

Goals:

1. A downstream module adds a kind, a decorator, a document, a generator,
   an auth provider and a command without editing a file in this
   repository.
2. The core-only binary is the same program with no extensions:
   `internal/cmd/superschematic-core` is `cli.New(cli.Config{})`. The
   installed binary, `cmd/superschematic`, is the same call with the
   official extensions (`docs/stack-model.md`, section 13).
3. Extension data round-trips through the TypeScript, JSON and YAML
   authoring forms and the persisted IR, and the core never knows its shape.
4. Mistakes fail closed and early. A bad registration fails when the
   registry is assembled, before any schema loads. An unknown kind,
   decorator, `extensions` key, `documents` key or behavior fails the load
   and names it.

Limits:

- Extensions are Go packages compiled into the binary. Loading one at run
  time is out of scope.
- The extension API (`registry`, `loader`, `cli`, `schemadeps`,
  `generator.Naming`) is not frozen before the first release; see the
  README, "Status".

## 3. The Extension interface and the Registry

`registry.Registry` holds every kind, decorator, document, generator, auth
provider, build-all hook, check, OpenAPI hook, tool hook, behavior and the
scalar catalog a run knows about. It is
built per command (or per test) and threaded through the loader
(`loader.WithRegistry`) and the generators (`Options.Registry`). There is no
package-level registry.

### 3.1 Package placement

The registry is the public `registry` package at the module root. Both the
loader and the generators consult it, so it sits below both in the import
graph. It imports the IR, the superscalar Go package,
`internal/loader/schemaconfig`, `internal/profile` and the generator leaf
packages `apigen` (with `apigen/sessionauth`), `envgen`, `codegen` and
`naming`. It must never import the loader root, the generator root,
`tsreader`, `schemafile` or `buildplan`, because those import it.

Three consequences:

- `AuthProvider` and `AuthModel` are declared in `apigen`, which consumes
  them, and aliased in `registry`. `apigen` cannot import the
  registry, because the registry imports `apigen` for `APIOutput`.
  `OpenAPIHook` and `ToolHook` are declared there for the same reason:
  the `api` generator runs them.
- Core registration is split by owner. `registry` registers the
  core kinds, the core decorators and the `session` auth provider in `New`.
  The core generators are registered by `generator.RegisterCore` in
  `internal/generator/core.go`, because their closures call generator
  internals.
- The entry points that run the core generators (`Assemble`,
  `RegisterCore`, `Run`, `RustAPIOf`) cannot live in `registry`:
  `internal/generator` imports `registry`, so `registry` importing it back
  would be a cycle. The public `generator` package holds them instead, as
  one-line forwards over `internal/generator`, whose tree stays internal.

An extension in another module cannot import `internal/`. It imports the
public packages at the module root:

| Package | What it is |
| --- | --- |
| `registry` | The registry itself (`Registry`, `Extension`, the specs, contexts and hook types, the stack model's specs and seams), plus the helpers an extension calls: `New`, `DecodeArgs`, `DecodeClassRef`, `ArgErrorf`, `ParseOutputs`, `DecodeOutput`, `EnvConfigOf`, `HasTable`, `AnalyzeSessionStores`, `AuthSnippetFunc`, `CoreScalars`, `ScalarCatalogOf`, `ScalarCatalogWithUploads`, `ScalarCatalogWithRawBodyChecks`, `ScalarCatalogWithNpmPackages`, `DefaultNaming`, `LoadNaming`, `ParseNaming`, `GoPublicIdentifier`, `RustIdentifier`. The names an extension needs from the generator's leaf packages (`EnvConfig`, `ToolSet`, `Tool`, `ToolKeys`, `ToolKeyValue`, `ToolEntry`, `ToolEntryKeys`, `EndpointInfo`, `APIOutput`, `RenderedFile`, the default vendor keys `OpenAPIDocsKey`, `OpenAPIReferenceKey`, `OpenAPISearchKey`, `OpenAPISortKey`, `DefaultToolScalarKey`, `DefaultToolReferenceKey`, `DefaultToolSearchKey`, `DefaultToolSortKey`, `DefaultToolGuidanceKey`) are aliased here, in `registry/exports.go` |
| `generator` | `Assemble` (the assembly sequence, section 3.2), `RegisterCore`, `Run` (a kind's generator pipeline, section 7.1), `RustAPIOf`, `RustAPIOfService`, `APIDir` and `TypesDir` (the Rust API crate the `api` generator writes, as `RustAPI` with its `RustEndpoint`, `RustParam`, `RustInput` and `RustPage` records, and where), `PydanticModelJSONSchema` and `PythonTypesModuleDir` (the JSON Schema Pydantic writes for a model of the Python types the `types` generator writes, byte for byte and with no Python in the build, and the module directory a file shipped with that package goes in), forwarded from `internal/generator` |
| `loader` | The frontend itself: `LoadService` and `LoadServiceWithConfig` with `WithRegistry`, `WithNaming` and `WithSchemaCatalog`, for extension tests against real fixtures; `NewDeclarationProgram`, a type-checked TypeScript program over in-memory files with the loader's compiler, lib files and module resolution, for an extension that checks declarations the schema frontend does not walk; `SchemaError` and `SchemaErrorList`, its located diagnostics. The per-format frontends and checks stay in `internal/loader`'s subpackages |
| `cli` | `cli.New`, `cli.Config`, `cli.CommandProvider` |
| `ir` | The IR, its own Go module, with the extension codecs (section 4.2) |
| `stack` | The stack model's resolver (`docs/stack-model.md`, section 6.10): `Resolve` over a stack, the facts of its services (`Service`, `Config`, `ConfigField`) and one environment, its failures (`Errors`, with a `Code` per check), and `Marshal`, `Unmarshal`, `Write` and `EnvironmentPath` for `environment.json`. An extension's tests resolve a stack over its platforms with it |
| `stack/resname` | How a stack target names what it makes on a platform (D97): `Join` (strings and references into one value), `Suffixed` and `Fitted` (a member of a parameterized environment's name, fit to the platform's limit), `Shorten`, `Fit` and `LiteralLength`, with `HashDigits` and `ParameterRoom`. The gcp, cloudflare and kubernetes targets name their resources with it, so one name shortens alike on each |
| `stack/migraterunner` | Where `superschematic-migrate`, the migration runner, is: `Find` and `FindWith` read `SUPERSCHEMATIC_MIGRATE` (`Env`), else search PATH for `Binary`, and refuse with how to install it. The local, cloudflare and workerd targets and the CLI's query and database commands find it with it |
| `schemadeps` | The dependency graph of the generated packages, which `build-all` writes to `<dist>/.deps.json` and, with `[deps] copy`, to a path a repository commits. Every package names the service that produced it. `Read`, `Closure`, `WriteFileAtomic` and `SyncCopy` (check or refresh the committed copy) are what an extension's command over the graph needs (section 3.8) |
| `childenv` | The environment of a child process that runs the project's code, an install's scripts, a build's plugins or cargo's build scripts (D47; `docs/stack-model.md`): `Environ`, an allowlisted environment with no credential and a scratch home, `Filter`, `WithHome` and `Denied`. An extension that builds the project on the deploy machine with `bun`, `go` or `cargo` (tailscale) runs them with `Environ` |
| `procexec` | How the core and the extensions run commands on the deploying machine: `Output` (run to completion, standard output kept, a failure an `*Error` with the trimmed standard error, which says no command line) and `OutputVia` (the same through a test's seam), `RunProject` (a build of the project's code under `childenv`'s environment), and `SetGroup`, `TerminateGroup`, `KillGroup` and `StopGroup`, a long-running process in a process group of its own, so stopping it stops its children. The local target, `stack dev` on the embedded and workerd targets and the cloudflare extension run with it |
| `fsutil` | The file-system steps the core and the extensions share: `WriteFileAtomic`, a write by way of a uniquely named temp file beside the target, renamed in and removed on failure, which `schemadeps.WriteFileAtomic` is and the workerd extension's state store and the provider-schema pin tool use |
| `uimodel` | The one reading of a schema a generated UI applies (#699): a field's label (`FieldLabel`, `Humanize`, `EnumOptions`, `SharedLabels`), the control a form gives it and the rules that bound it (`ValueControlOf`, `HTMLPattern`), how a form holds an object type's fields (`Forms`, `Struct`, `Field`: nested objects, rows, groups, JSON text, defaults, money), and the `@display` rules a record's components follow (`Noun`, `TitleField`, `SummaryFields`, `CurrencyOf`, `Shown`), with the record of a result type and how each value shows (`Records`, `Record`, `Shape`), an operation's argument as a form field (`Forms.ArgumentField`), a file field's upload (`FileOf`) and where a reference's choices come from (`FieldReference`, `ArgumentReference`). It writes no code: Topcoat renders it as Rust, and the TypeScript SDK's `ui` output (`internal/generator/tsuigen`) as TypeScript |

`registry` and `loader` are the implementation, not alias packages over
`internal/` (D2, #629). `generator` is the one forwarding layer left, for
the import cycle above.

### 3.2 Assembly

A registry is assembled in four steps:

```go
reg := registry.New(naming)        // core kinds and decorators, session
err := generator.RegisterCore(reg) // core generators
err = reg.Use(exts...)             // each extension's Register, in order
err = reg.Finalize()               // cross-reference checks; now fixed
```

`generator.Assemble(naming, exts...)` runs all four; `build`, `build-all`,
`json-schema`, `format` and `behaviors` call it once per invocation.
`generator.CoreRegistry(naming)` runs them with no extension and panics on
error. `generator.Run` falls back to a core-only registry when
`Options.Registry` is nil and returns an error when the naming selects an
auth provider the core does not have.

`Use` is fail-closed. An extension with an empty name or a name that
contains a dot, or a `Register` that returns an error, stops `Use`; the
error is recorded and `Finalize` returns it, so a half-registered extension
cannot be used.

Each `Register*` method checks its own spec:

| Method | Rejects |
| --- | --- |
| `RegisterKind` | an empty name, a duplicate name |
| `RegisterDecorator` | an empty name or target, no `Packages`, an extension decorator without `Apply`, a duplicate `(Name, Target)`, an `Args` schema that does not compile |
| `RegisterDocument` | an empty name, a duplicate name |
| `RegisterGenerator` | an empty name, no `Generate`, a duplicate name, an `OutputSchema` without an `OutputKey` or one that does not compile |
| `RegisterAuthProvider` | a nil provider, an empty name, a duplicate name |
| `RegisterBuildAllHook` | an empty name, no `Run`, a duplicate name |
| `RegisterCheck` | an empty name, no `Verify`, a duplicate name |
| `RegisterOpenAPIHook` | an empty name, no `Edit`, a duplicate name |
| `RegisterToolHook` | an empty name, neither `Edit` nor `Entry`, a duplicate name |
| `RegisterRateLimitKey` | an empty name, `ip` or `principal`, no `GoPrincipal`, a duplicate name |
| `RegisterInputDecodeAnswer` | no `Extension`, an input type, import path, package name, function or comment that fails `Validate`, a second answer for the input type |
| `RegisterScalars` | an empty owner, a nil catalog, a second catalog, a row whose primitive reads as object that the validators would check as a string: no `JSONSchemaType` of `object`, `array` or `any`, a pattern or a length beside `object` or `array`, or upload metadata |
| `RegisterToolInvocationPolicy` | no `Extension`, a key, value list or default that fails `Validate`, a second policy |
| `RegisterPlatform`, `RegisterConnector`, `RegisterTarget`, `RegisterDNSPlatform`, `RegisterProvisioner` | the stack model's specs; `docs/stack-model.md`, section 6.7, lists what each refuses |
| `RegisterCapabilityProfile` | no `Name`, a second profile (section 3.19) |
| `RegisterBehavior` | a declaration that does not decode or has an unknown key, a malformed name or one that does not belong to the registering extension, a duplicate name, a schema that does not compile, a params or precondition schema that is not an object schema or does not set `"additionalProperties": false`, a create params schema that is not an object schema or whose `additionalProperties` is neither `false` nor a schema, an operation or field name that is malformed or repeats, an operation named like one every schema has, a veto code that is not lowercase snake case or repeats (section 3.16) |

Every one of them fails after `Finalize`.

`Finalize` checks what needs the whole registry:

- `auth_provider` in the naming file names a registered provider. The
  error lists the registered ones.
- Every `KindSpec.Pipeline` entry names a registered generator, and that
  generator's `Kinds`, when set, include the kind.
- Every `Kinds` list on a generator, decorator, document or check names
  registered kinds. A misspelt or missing kind fails assembly instead of
  leaving the spec inert for it.
- No two generators claim the same `OutputKey`.
- Every behavior's `requires` and `conflicts` name registered behaviors,
  other than itself and not the same one in both, and each of its
  operations' `invocationPolicy` is a value of the policy in force
  (section 3.15), whichever extension registered it.
- Every connector joins registered platforms of the kinds its edge joins.
  Every platform a target names is registered and of the right kind, and
  so is any DNS platform or provisioner it names (`docs/stack-model.md`,
  section 6.7).
- A capability profile names registered constructs alone and leaves a
  schema kind, and no second profile was registered (section 3.19). The
  error lists every name that is not registered, by category and sorted.

`Registry.Extensions()` is the set of names passed to `Use` or set on a
spec. It closes the data-form `extensions` objects (section 5).

### 3.3 KindSpec

A kind is the `kind` of a schema config and `ir.Schema.Kind`. The spec
decides what a schema of that kind may author and which generators run.

| Field | Read by | Meaning |
| --- | --- | --- |
| `Name` | everything | the kind string |
| `Extension` | `Extensions()` | the registering extension; empty for core |
| `StructRole` | TypeScript walker | the `ir.Role` of a plain class: `DBTable` for DB, `EmbeddedStruct` elsewhere |
| `SourceProjectionRole` | TypeScript walker | the role of a `@source(...)` class; zero forbids `@source` |
| `AllowsOperationSets` | TypeScript walker | whether classes with methods are allowed; only API sets it |
| `ForbiddenPackages` | verify | authoring packages the kind may not import, keyed by declaring package |
| `AllowedReferences`, `DeniedReferences` | verify | cross-kind type references: an allowlist, a denylist, or neither |
| `Pipeline` | `generator.Run` | generator names, in run order; empty is valid |
| `NoSentinel` | `build`, `build-all`, sentinel sweep | the kind groups other services; no `src/service.generated.ts` is written for it |
| `ImportsSiblingSentinels` | `build`, verify | schema files import other services' sentinels as values; `build` writes every sibling's sentinel first, and verify applies no reference rule to those imports |
| `Verify` | verify | extra checks on the assembled schema, after the core checks, in every frontend |

The core kinds:

| Kind | Struct role | `@source` role | Operation sets | Pipeline |
| --- | --- | --- | --- | --- |
| `DB` | `DBTable` | not allowed | no | `sql`, `orm`, `types` |
| `API` | `EmbeddedStruct` | `APIView` | yes | `types`, `api`, `sdks` |
| `General` | `EmbeddedStruct` | `EmbeddedStruct` | no | `types`, `envConfig` |
| `Stack` | `EmbeddedStruct` | not allowed | no | `stack` |

DB may not import `@superschematic/api`, API may not import
`@superschematic/db`, General and Stack may import neither. DB may
reference General types, API may reference DB, General and other API types
(D66), General may not reference DB or API types, and Stack references no
other service's types. A Stack service names the services it deploys by
their sentinels, so it sets `ImportsSiblingSentinels`, and nothing names
it, so it sets `NoSentinel` (`docs/stack-model.md`, section 4.1).

`ir.SchemaKind` is a named string with constants for the four core kinds.
Any registered name is a valid value.

### 3.4 DecoratorSpec

A decorator spec is keyed by `(Name, Target)`. The same name may be
registered for several targets; the core does this for `jsonField`,
`docs`, `icon` and the middleware trio.

| Field | Meaning |
| --- | --- |
| `Name` | the name without `@` |
| `Extension` | the registering extension; empty for core |
| `Packages` | the npm packages that declare the decorator; each joins the authoring set (section 6.1) |
| `Target` | `TargetType` (class), `TargetField` (property), `TargetOperationSet` (class with methods) or `TargetOperation` (method) |
| `Kinds` | kinds the decorator is allowed in; nil means any |
| `Args` | the JSON Schema of the single argument; nil means no argument, written as `true` in the data forms |
| `Apply` | writes the decorator into the IR node |

`Apply(node, args, site)` receives the statically evaluated arguments
(strings, `float64`, bools, nil, `[]any`, `map[string]any`), after both
frontends have validated them against `Args`. Only the `null` literal
evaluates to nil: `[]` and `{}` are an empty `[]any` and `map[string]any`
from the TypeScript form, as the data forms decode them, so an empty list
reaches `Args` and the IR as `[]`, not `null`. `registry.DecodeArgs` decodes
the argument into a Go struct. An `ArgError` (`registry.ArgErrorf`) points
the TypeScript diagnostic at one argument instead of the decorator.

An argument can name a class as a value, in any decorator, core or
extension: `@pairsWith(Accessory)`, `{ of: Backend }`. The TypeScript
frontend resolves the identifier, through any import alias, to the class it
declares and evaluates it to the class reference `{"class": "Accessory"}`
(`ir.ClassRef`), which holds the declared name, unqualified. The data forms
write the same object, so `Apply` sees the same value from every form and
the slot stores it as written. A class declared in another service's
package is recorded in the schema's `Imports` under that package, as a
field type from it is, so the kind's import rules apply and `schema.config`
must declare the dependency. Three registry names serve an extension:

| Name | Use |
| --- | --- |
| `registry.ClassRefSchema` | the JSON Schema of a class reference, for the place in `Args` that takes a class; a name in a string there fails in both forms |
| `registry.ClassRef` | the Go type, a member of the struct `DecodeArgs` fills or of a codec struct |
| `registry.DecodeClassRef(v)` | reads one class reference, such as a whole argument, into the class's name |

The shape is reserved. In a decorator's value under an `extensions` slot,
an object whose only key is `class`, holding a string, is a class reference
wherever it sits. After the schema is assembled, verify fails the load,
in every form, when the schema neither declares nor imports a type of that
name: `type "Product": @pairsWith names class "Missing", which this schema
neither declares nor imports`. That check is what holds the data forms to a
real class. The TypeScript form has the compiler too, and it refuses an
object literal of that shape: a schema names the class itself. A core
decorator that keeps a class in a typed IR field checks it with a rule of
its own, as `@graphMember`'s `graph` is checked.

A core spec can also take class type arguments. `DecoratorSpec.TypeArgs()`
is their number; `@projection<Source>` and `@join<Table>` take one each.
The TypeScript frontend resolves each type argument to the name of the
schema class it references and passes the names to `Apply` ahead of the
value arguments, and an `ArgError` index counts them first. Only the core
sets it: the data forms write core decorators as typed IR fields and have
no place for a type argument in an extension slot.

`Node` holds the schema and the target holder: `Type`, `Field` or
`OperationSet`. Operations are `FieldDef`s with an HTTP method, so
`TargetOperation` sets `Field`. `Apply` should read only the target: the
data-form readers also fill the enclosing type or operation set, the
TypeScript walker does not.

Core decorators write typed IR fields. Extension decorators write the
node's `Extensions[<extension name>]` slot (section 4). A directive that
only one distribution reads is an extension decorator, not a typed field:
D18 removed twelve such fields from the core IR on
that rule. A spec with no `Args` takes no argument, as acme's `@feedKey`
does, and the data forms write its value as `true`. A spec with a nil
`Apply` is a marker the frontend interprets itself; only the core registers
those (`trait`, `source`, `envVars`, `versioned`, `versionGraph`,
`graphMember`), and `RegisterDecorator` refuses an extension decorator
without `Apply`. `source` and `graphMember` name classes (`@source(Product)`,
`graph: Recipe`), but each would lose a diagnostic or change the IR as an
`Apply`, so they stay markers. `@source` projects the class's flattened
fields, which `Apply` cannot reach, and records no import for a
cross-service target. `versionGraph`, which names no class, and
`graphMember` are read before the type's fields resolve, as `versioned` is,
so their errors are reported when a field fails; `graphMember` also reports
each bad property at that property's value.
`registry/core_decorators.go` gives the reasons beside each
registration.

A decorator has a TypeScript half: a function the extension's npm package
exports that does nothing at run time, so the author gets completion and
`tsc` checks the argument type. The Go spec is the authority.

### 3.5 DocumentSpec

A document is an input that does not belong in a schema file: a sidecar
next to `schema.config.*` that the loader reads and stores on the schema.
A region table or anything a different team edits is the usual case;
acme's `catalog.config.yaml` is one. With `Kinds` nil, a document may be
an extension's only registration.

| Field | Meaning |
| --- | --- |
| `Name` | the key under `Schema.Documents` and under `documents` in a data-form schema file |
| `Extension` | the registering extension |
| `File` | the sidecar path relative to the service directory |
| `Kinds` | kinds that may carry the document; nil means any |
| `Loader` | reads the sidecar and returns its JSON plus the files it depends on |
| `Schema` | the JSON Schema of the loaded document |
| `Dirs` | the directories `Generate` writes under the output root |
| `Generate` | emits the document's outputs; nil for a document that only a build-all hook reads |

Loading (`loader/documents.go`), for every registered spec with a
`Loader`:

- A spec with a `File` runs only when that file exists. Absence is not an
  error. A spec with no `File` runs once per service.
- A sidecar in a service whose kind is not in `Kinds` is a load error.
- A sidecar for a document the data-form schema files already define under
  `documents.<name>` is a load error.
- The loaded JSON is stored in canonical form (section 4.2). The imports
  the loader returns join `Schema.AuthoringImports`, which the build cache
  tracks for invalidation.

`LoadContext` gives the loader the service path, the schema loaded so far,
its config, the registry, the discovered schema set (`Catalog`, only under
`build-all`), `DecodeData` (read a JSON or YAML file and validate it against
a JSON Schema) and `RunModule` (evaluate a TypeScript module with the bun
harness and return its default export as JSON).

A spec without a `Loader` is data-form only: the document can appear under
`documents.<name>` in a JSON or YAML schema file and nowhere else.

Document generators are driven by presence, not by the kind's pipeline
(section 7.1).

### 3.6 GeneratorSpec

| Field | Meaning |
| --- | --- |
| `Name` | the identifier a `KindSpec.Pipeline` names |
| `Extension` | the registering extension |
| `Kinds` | kinds whose pipelines may name the generator; it is appended to those it is not named in. nil means any kind and appended to none |
| `OutputKey` | the `outputs.<key>` of `schema.config` the generator claims |
| `OutputSchema` | the JSON Schema of `outputs.<key>`, compiled at registration. `ParseOutputs` validates the section against it before any generator runs, whichever form the config is in. nil leaves the section to the generator |
| `Dirs` | the directories the generator writes for this run |
| `Enabled` | whether it runs; a non-empty reason is recorded in `Result.Skipped`. nil means enabled |
| `Generate` | writes the outputs |
| `RendersFieldBehaviors` | the generator's output covers what a table's behaviors add, implemented by it or anchored on a field, or nothing of the table at all; without it, `Run` refuses a schema one of whose tables composes one, or that imports or projects such a table of a DB service (section 3.16) |

A generator reaches a kind in one of two ways. The kind's `Pipeline` names
it, and it runs at that position. Or the generator lists the kind in
`Kinds` and the kind does not name it, and it runs after the kind's own
pipeline, in registration order. The second way is how an extension adds
output to the core kinds without touching them: acme's `acmeManifest`
lists `DB`, `API`, `General` and `Catalog` and has no `OutputKey`, so it
runs on every build and a schema config cannot turn it off.

`GenerateContext` is the per-run state every generator in a pipeline
shares: the schema, its config, the parsed outputs, the options, the
registry, memoized `LoadDependency`, `APIOutput` and `EnvConfig`
closures, and the `Result`. `Done(key, dir)` and `Skip(key)` record
outputs. A generator that writes a file among a service's sources, at a
path its config gives, as the core ones write projection migrations and
route scaffolds, passes the path and the content to `Options.WroteSource`
when that is set: a build gives a service whose sources changed meanwhile
no stamp (section 7.4), and so tells the file from an edit.
`InstallTargetDir` resolves a directory relative to the repository root for
a generator that installs files outside the output root.

The core generators:

| Name | Output key | Writes |
| --- | --- | --- |
| `types` | `types` | Go, TypeScript, Python and Rust types, one switch per language |
| `sql` | `sql` | Postgres DDL, projection views with their migrations and Arrow schemas, and SQLite DDL when `outputs.sql.dialects` lists `sqlite`; implied by the DB kind, and `outputs.sql` places the view migrations (`migrationsDir`), sets their role (`viewOwner`, and per-pool overrides in `viewOwners`), qualifies the tables the views read (`sourceSchema`) and lists the dialects (`dialects`) |
| `orm` | none | the Go ORM; implied by the DB kind |
| `api` | `api` | the Go chi server, the Rust axum crate or the TypeScript Hono package (`outputs.api.language`), and OpenAPI |
| `sdks` | `sdk` | TypeScript, Go, Python and Rust clients, one switch per language |
| `envConfig` | none | the environment loader for a schema with an `@envVars` class |
| `stack` | none | each environment of a Stack schema's stack, resolved, as `environment.json` (`docs/stack-model.md`, section 4.1). It loads the services the stack reaches with `LoadDependency`, and reads their outputs from the configs `Options.LoadDependencyConfig` supplies, which every build sets |

### 3.7 AuthProvider

An auth provider supplies the authentication half of a generated API. The
core registers `session`; an extension registers others with
`RegisterAuthProvider`, and `auth_provider` in the naming file selects the
one the `api` generator renders with. Section 8 is the design.

### 3.8 BuildAllHook

```go
type BuildAllHook struct {
    Name      string
    Extension string
    Run       func(ctx context.Context, bc BuildAllContext) error
}
```

`build-all` runs the hooks once, in registration order, after every
service's output is in place and the dependency graph (`.deps.json`) is
written. They run on every `build-all`, including one where every service
was up to date or restored from the build cache and nothing was built. The
first error stops the run and is wrapped as `build-all hook <name>: ...`
so the failing hook is named. `BuildAllContext` carries the service names
in build order, `Services` (every discovered service in build order as a
`BuildAllService`: name, kind, service directory and the output
directories the build cache stores and restores), `SchemaFor` (the loaded
IR of a service this process loaded, so not one it restored or found up to
date), the repository root, the output root, the naming and the log.
`build` of a single service runs no hooks.

A hook is for output that needs every service at once, such as values
merged across services into one chart. It reads what it merges from
`Services[i].OutputDirs`, which a cached run fills as well as a full one.
The core registers one, `tasks-install`, which installs each Tasks
service's task file, and the workflow of each CI renderer its config
names, from its output directory (section 3.17, D203); it is
a hook because a build that restores the service from the cache runs no
generator. acme's `acmeInventory` merges every service's
manifest (section 10); `cli/build_all_hooks_test.go` covers ordering, error
attribution and a hook across built, up-to-date and cache-restored runs.

A command that works on the dependency graph after the build, such as a
pin command, reads the committed copy `[deps] copy` names and keeps it
current with `schemadeps.SyncCopy`. The core ships none;
`Example_pinCommand` in `schemadeps/example_test.go` is one in miniature.

### 3.9 The CLI

`cli.New(cli.Config, ...registry.Extension)` returns the root cobra command
with `build`, `build-all`, `json-schema`, `format` and `behaviors`, plus the
commands of every extension that implements `cli.CommandProvider`:

```go
type CommandProvider interface {
    Commands() []*cobra.Command
}
```

`build`, `build-all`, `json-schema`, `format` and `behaviors` each resolve
their naming file first (`--naming`, or `superschematic.toml` at the schemas
root; the defaults for `json-schema` and `behaviors`) and then assemble a
fresh registry with `generator.Assemble(naming, exts...)`. The registry
therefore cannot exist when `cli.New` runs, which is why subcommands hang
off the extension value rather than the registry. An extension command that needs a
registry assembles one the same way; acme's `describe` does.

`cli.Config` names the binary in usage text (`Name`) and can replace the
root descriptions (`Short`, `Long`). A binary is its `main` calling
`cli.New(...).Execute()`. The installed `cmd/superschematic` passes the
official extensions, and the core-only `internal/cmd/superschematic-core`
passes none.

`cli.Config.ToolDigest` replaces the hash of the running executable in
every `build-all` cache key and stamp (section 7.4). Each command tree
created by `cli.New` keeps its own digest. An empty value keeps the
executable hash. Renaming a config field produces a compile error at
the call site. The linker silently ignores an `-ldflags -X` flag that
names a renamed variable.

`json-schema` emits the data-form schema for the binary's registry
(section 5). `format` reads and writes the file with the binary's registry,
so a file that uses an extension's kind, decorators, documents or tool
invocation policy key converts in a binary that links the extension.
Node-level extension data (on types, fields, operation sets and operations)
converts to TypeScript as the extension's registered decorators. Schema-level
extension data and sidecar documents have no TypeScript authoring form and
convert between JSON and YAML only; the TypeScript writer refuses them
instead of dropping them.
`behaviors` writes the declaration of each behavior the binary registers
into the npm package that implements it (section 3.16).

### 3.10 Scalar catalog

The loader hydrates every scalar a schema references from the registry's
`ScalarCatalog`: one superscalar `ScalarMetadata` row per canonical name.
With no registration, `Scalars()` returns `CoreScalars()`, the catalog of
the superscalar Go package the core links (D3, D4).
A row's `Symbol`, `TypeScriptType`, `PythonType`, `RustType`, `SQLType` and
`JSONSchemaType` become the scalar's `go`, `typescript`, `python`, `rust`,
`sql` and `json_schema` type mappings, which the generators read. A
`RustType` that declares a type (`struct Location { ... }`) instead of
naming one is skipped, and rustgen maps that scalar itself.

`RegisterScalars(owner, catalog)` replaces that catalog. It exists for a
distribution that assembles its own scalar package over the generic set and
needs the loader to accept its extra names and the generators to emit their
symbols. One catalog per registry; a second registration is an error that
names both owners. `registry.ScalarCatalogOf` wraps a metadata map as a
catalog. A row whose primitive the loader reads as object
(`ir.CatalogLanguagePrimitive`: `Object`, `JSON`, `Type`, `jsonb`, or a
spelling it does not know) must be one the validators hold to JSON: a
`JSONSchemaType` of `any`, or of `object` or `array` with no pattern and
no length, and no upload metadata. `RegisterScalars` reads each row as the
loader hydrates it and refuses a catalog with a row that is not
(`ir.ScalarDef.ObjectJSONError`). The loader holds every scalar to the
same rule once it is hydrated (`ir.Schema.ValidateHydrated`), so a schema
file's own scalar needs the mapping too (D14, amended: a scalar that holds
JSON says which JSON).

A `ScalarMetadata` row has no upload fields, and superscalar's core set has
no upload scalar. A catalog that implements `UploadCatalog` declares its
file-upload scalars beside the rows: `Upload(canonical)` returns a
`ScalarUpload`, the `ir.FileUploadConfig` (size limit, allowed MIME types,
category) and optional `ir.ImageConstraints`. `registry.ScalarCatalogWithUploads`
wraps a catalog with a map of them and rejects a name the catalog does not
define. The loader copies the metadata onto the scalar's `FileUpload` and
`ImageConstraints` when it hydrates, so a field of the scalar is a
multipart file part in the generated APIs and SDKs. The loader checks
`Validate<T, { uploadMaxBytes }>` after hydration, in every form
(`ir.Schema.ValidateHydrated`): the bound must be positive and the field a
single scalar whose hydrated def carries `FileUpload`. The frontends'
own validation (`ir.Schema.Validate`) runs before hydration and leaves the
bound alone. acme registers a catalog with one upload scalar, `Acme.Photo`
(section 10); `registry/scalars_test.go` and
`loader/upload_max_bytes_test.go` cover the seam.

A catalog that implements `RawBodyCheckCatalog` names a raw-body check for
some of its scalars: `RawBodyCheck(canonical)` returns a
`ScalarRawBodyCheck`, a Go function that a generated route calls on the
raw JSON of its request body before decoding it. A distribution uses one
when decoding a value of the scalar loses something a write must refuse,
such as a key the decoded form has no place for.
`registry.ScalarCatalogWithRawBodyChecks` wraps a catalog with a map of
checks and composes with `ScalarCatalogWithUploads` in either order.

- The check names `ImportPath`, the `PackageName` routes.go imports it
  under, and `Func`, whose signature is
  `func(body []byte, fields ...string) E` with `E` the scalar package's
  `ValidationErrors`. The function reports each error at its path under
  the field it names.
- `ErrorsVar` (default `checkErrors`) names the result variable, and
  `Comment` writes line comments above the call. Both exist so a
  distribution can keep the output of a generator it ported byte for byte.
- For an input type with single-valued top-level fields of the scalar, the
  Go route calls
  `if <ErrorsVar> := <PackageName>.<Func>(body, "<field>", ...); <ErrorsVar>.HasErrors()`
  and answers 400 with the result. It does so in each place it decodes the
  input from JSON: the body of a route without file uploads, and the JSON
  body or the multipart `data` part of a route with them. The call follows
  the refusal of a null body and precedes `json.Unmarshal`. The comment is
  written in the two JSON-body paths only.
- Scalars that share a check share one call. A list or a map of the scalar
  is not named. A scalar without a check gets no call and no import, so the
  output for a catalog without checks is unchanged.
- The wrapper rejects a name the catalog does not define and a check whose
  call would not compile (`apigen.RawBodyCheck.Validate`). apigen also
  rejects two checks that import different packages under one name.
- Only the Go API generator renders the calls; the Rust and TypeScript
  servers do not.
- An auth provider whose `routesImports` snippet needs a check's package
  asks `APIOutput.ImportsRawBodyCheckPackage` and leaves its own import
  out.

D24 records the decision. `internal/generator/apigen/raw_body_check_test.go`
covers the seam, including a generated router that refuses a body before
decoding it.

A catalog that implements `NpmPackageCatalog` names the npm package that
exports a namespace of its scalars' TypeScript brands:
`NpmPackage(namespace)` returns it. A TypeScript schema writes a scalar as
its canonical name, `Acme.Photo`, and imports its namespace, `Acme`, from
the package that exports it. The loader reads the brand through whatever
import the schema wrote, but `format --to=ts` must write the import, and a
`ScalarMetadata` row has no field for the package.
`registry.ScalarCatalogWithNpmPackages` wraps a catalog with a map keyed by
namespace, the part of a canonical name before its first dot
(`{"Acme": "@acme/schema"}`), and composes with the other two wrappers in
any order.

- The TypeScript writer imports a namespace from the package the catalog
  names for it, and any other from `scalar_npm_package`, the scalar
  library, which exports the core table's namespaces.
- A scalar the core table does not have, in a namespace the catalog names
  no package for, has no package the writer knows exports its brand, so
  the writer fails and names the scalar and its namespace. Without the
  rule it would import the namespace from superscalar, and the file would
  not compile.
- The wrapper rejects a namespace no scalar of the catalog is in, a
  canonical name given as a key, and a package that is empty, relative or
  absolute.
- A distribution that sets `scalar_npm_package` to a scalar package of
  its own still names that package for each namespace it adds: the writer
  takes `scalar_npm_package` to export the core table's namespaces only.

acme names `@acme/schema` for `Acme` (section 10). D4 has the decision;
`registry/scalars_test.go` covers the wrapper, and
`TestFormatCommand_JSONToTSImportsAnExtensionScalarFromItsPackage` in `cli`
and acme's `TestAcmePhotoRoundTripsThroughTypeScript` write a schema with an
extension's scalar to TypeScript and load it back.

### 3.11 Extension configuration

`superschematic.toml` carries the core's naming keys
(`docs/src/content/docs/reference/naming.md`) and one table per extension:

```toml
[extension.acme]
region = "eu"
```

The naming parser keeps every `[extension.<name>]` table undecoded and
rejects any other unknown top-level key. `Registry.ExtensionConfig(name)`
returns the table, or nil when the file has none. The extension owns the
keys and should reject the ones it does not know, so a typo fails the build;
acme's `decodeConfig` does. A table for an extension the binary does not
link is never read.

Three core keys exist for extensions: `auth_provider` selects a provider,
`authoring_packages` lists npm packages whose exports the TypeScript
frontend accepts, and `[package_aliases]` maps a distribution's
republished package names onto the core packages that declare the symbols.
`build-all` and `build --with-deps` accept a `schema.config.ts` that imports
the config package under any name the table maps onto
`@superschematic/schema-config`; acme's configs import
`@acme/schema-config`.
A distribution also sets `metadata_key_prefix` (default `superschematic.`),
the namespace of every metadata key in the Arrow schemas the `sql`
generator writes for projection views; `vendor_extension_prefix` (default
`x-superschematic`), the prefix of the vendor-extension keys written into
OpenAPI documents, SDK and MCP tool documents, and `values-schema.json`;
`scalar_jsdoc_tag` (default unset),
the JSDoc tag the TypeScript types write above every scalar-typed field
(`/** @<tag> Contact.Email */`) for a tool that reads the declaration
files; `history_actor_setting` (default
`superschematic.history_actor_id`), the Postgres setting a versioned
table's history trigger reads a delete's actor from; and `[deps] copy`,
the committed path of the dependency graph (section 3.8). The first four
are names in the output, so they are naming keys rather than registrations
(D10, D13).

### 3.12 CheckSpec

```go
type CheckSpec struct {
    Name      string
    Extension string
    Kinds     []string
    Verify    func(schema *ir.Schema, r VerifyReporter)
}
```

A check is a verification rule over schemas of any kind, the core kinds
included. It is how an extension enforces its policy on what the core
decorators write, which `KindSpec.Verify` cannot do for a kind the
extension did not register. `Kinds` limits the kinds it runs on; nil means
every kind. Verify (`internal/loader/verify`) runs the core checks, then
the kind's own `KindSpec.Verify`, then every check for the kind in
registration order, once per load and in every frontend. An error the check
reports fails the load.

The core registers none. acme registers four (section 10): the `@icon` set,
the `@docs` audiences, `@mcp` on every `shop-api` operation, and a first
row rule on every projection view. `registry/checks_test.go`
covers registration and ordering.

### 3.13 OpenAPIHook

```go
type OpenAPIHook struct {
    Name      string
    Extension string
    Edit      func(schema *ir.Schema, doc map[string]any) error
}
```

The `api` generator builds the OpenAPI document, then runs every hook in
registration order before it writes the file. A hook gets the API schema
and the document as decoded JSON (objects `map[string]any`, arrays `[]any`,
numbers `json.Number`, so no literal changes on the way back out) and edits
it in place. An error fails the generator and names the hook. With no hook
the document is written as built.

The core registers none. The core writes an operation's `@docs` record
under `registry.OpenAPIDocsKey` (`x-superschematic-docs`); acme's
`acmeDocsKey` moves it to `x-acme-docs`.

### 3.14 ToolHook

```go
type ToolHook struct {
    Name      string
    Extension string
    Edit      func(schema *ir.Schema, tools *ToolSet) error
    Entry     func(schema *ir.Schema, tool ToolEntry) (ToolEntryKeys, error)
}
```

A tool hook edits what the SDK generators publish about an API's MCP tools.
The `ToolSet` holds the vendor keys of the tool documents (`ToolKeys`: the
key a scalar argument names its scalar under, the keys of a value's
reference (D61), of a search argument's mark (D62) and of a sort
argument's mark (D60, amended), the `_meta` key of
a visible tool's `@docs` guidance, and extra keys written at the root of
every argument schema) and one `Tool` per operation, whose `MCP` field is
a copy of the resolved `@mcp` record the hook may edit. Hooks run in
registration order in the `api` generator, before the tool collision
checks; the SDK generators publish what they leave. An error fails the
generator and names the hook. With no hook the keys are
`DefaultToolScalarKey` (`x-superschematic-scalar`),
`DefaultToolReferenceKey` (`x-superschematic-reference`),
`DefaultToolSearchKey` (`x-superschematic-search`),
`DefaultToolSortKey` (`x-superschematic-sort`),
`DefaultToolGuidanceKey` and no extra keys.
A hook may change a visible tool's invocation policy, but only to another
value of the registry's policy (section 3.15); the generator checks every
tool again after the hooks.

`Entry` adds keys of the extension's own to one tool's entries: top-level
keys of its entry in `tools/schema.json` (`ToolEntryKeys.Tool`), keys of
its `mcp` record there (`MCP`) and keys of its entry in
`tools/mcp-audit.json` (`Audit`). Each SDK generator calls it once per
tool, in registration order and after every hook's `Edit`, with a
`ToolEntry`: the tool's name, operation id and namespace, the schema's
operation, the `mcp` record the documents write, its description and its
argument schema as JSON. A key the core writes in that place
(`apigen.CoreToolEntryKeys`), a key added there twice, an empty key, a
value that does not encode as JSON and `mcp` record keys on a tool
without an `@mcp` record fail the generator, naming the hook and the
tool. A hook needs an `Edit`, an `Entry` or both; with no `Entry`, or one
that adds nothing, the documents are byte for byte the core's.

The core registers none. acme's `acmeTools` writes its own keys, fills
in each tool icon's family and style, and adds each tool's argument names
and, on a visible tool of `shop-api`, the surface it is offered on.

### 3.15 Tool invocation policy

A visible MCP tool's `@mcp` record carries an invocation policy: whether a
client runs the tool when a model calls it or asks the person first. The
policy is a core field whose key, values and default a distribution may
spell its own way, so a registry holds one `ToolInvocationPolicy`
(declared in `apigen`, aliased in `registry`):

| Field | Meaning |
| --- | --- |
| `Extension` | the registering extension; empty only for the core's |
| `Key` | the key inside `@mcp({...})`, in the data forms' `mcp` record, in the IR and in every tool document |
| `Values` | the allowed values, in the order `tools/index.ts` types them |
| `Default` | the value a visible tool gets when `@mcp` omits `Key` |
| `Confirm` | the values whose tools an API's MCP endpoint runs only once the person confirms the call (D93); empty confirms every value but `Default` |

The core's is `invocationPolicy`, `auto` or `ask`, `auto` by default, `ask`
confirmed.
`RegisterToolInvocationPolicy` replaces it. A second registration is an
error that names both extensions, so two extensions that disagree fail
assembly. `Registry.ToolInvocationPolicy()` returns the one in force.

The policy is read in five places, all through the registry:

- The core `@mcp` decorator's `Apply` accepts `Key` with a value from
  `Values`, fills in `Default` for a visible tool, and names the build's
  key when an author uses the core key under another policy.
- The data-form JSON Schema adds `Key` to `OperationMCP` with `Values` as
  its enum and `Default` as its default (section 5), and the readers fill
  in `Default`.
- The `api` generator resolves every visible tool against it again, after
  the tool hooks, for IR that did not come through the loader.
- The SDK generators write `Key` at fixed positions and type it in
  `tools/index.ts` as the union of `Values`.
- The TypeScript API generator marks each tool of `mcp.ts` whose value
  `Confirm` lists, and the Rust API generator each tool of
  `src/router/mcp.rs` (D116), and the endpoint confirms its calls (D93).

In the IR the policy is `OperationMCP.Invocation`, an `ir.MCPInvocation`
holding the key and the value, which `OperationMCP`'s JSON and YAML
encoders write after `hiddenReason`. The IR needs no registry to encode or
decode it; the loader holds it to the registry's policy.

The TypeScript half is `MCPToolOptions` in `@superschematic/api`: the
options a visible tool's `@mcp` takes besides `handle` and `_meta`. An
extension's authoring package adds its key by module augmentation. The
TypeScript frontend type-checks schema files, so a schema whose program
does not include the augmentation fails the load at the key.

### 3.16 BehaviorSpec

A behavior is code that adds fields, operations, checks and storage to a
type when the behaviors' core runs the schema: a state machine,
dependency edges between instances, a rating. A type composes several.
D16 is
the design; this section is what the compiler does
with them. It declares, carries and checks behaviors; it runs none.

```go
type BehaviorSpec struct {
    Extension   string
    Package     string
    Rules       BehaviorRust
    Declaration json.RawMessage
}

type BehaviorRust struct {
    Crate    string // the Cargo package name
    Path     string // its directory, relative to the project
    Register string // the Rust expression the project's rules crate adds
}
```

`Package` is optional: the npm package the behavior's registration
names, which the `behaviors` command's `--package` keeps (below). When set
it must be an npm package name. A core behavior a General schema composes
with `@behavior` names `registry.ComposablePackage`, whose value,
`@superschematic/engine`, keeps the name of the engine that ran it, which
D103's step 7 deleted, beside
the work queue's and commerce's packages (D103, #587). One that only a table composes, which the
behaviors' core alone runs (D104: `Seats`, `Reconcile`, `Schedules`,
`Pool`), names `registry.RulesPackage`, `@superschematic/rules`, the npm
package that ships the core; `registry.GeneralSchemaComposes` is false for it
alone. `RegisterBehavior` refuses `RulesPackage` on an extension's spec.

`Rules` is optional too: the Rust crate whose implementation of the
core's hooks runs an extension's behavior on the behaviors' core (D103's
step 5), a crate implementing `superschematic_rules::Behavior`, which the
project's rules crate adds to the core's behaviors. `Crate` is its Cargo
package name (a letter, then letters, digits, `-` and `_`, at most 64
characters); `Path` is its directory relative to the project, the parent
of the schemas root that the `[paths]` keys are relative to as well,
slash-separated, clean and not absolute; and `Register` is the expression
`Core::with` takes, a Rust path into the crate (its name with `-` folded
to `_`, then `::<Name>`), called with no arguments or not. The core's own
behaviors are the core's crate and name none. acme.Rating names none
either: its rules are the declarative vocabulary's, which the core
interprets (D103's step 5).

For a DB schema whose tables compose a behavior with a `Rules` crate, the
core's `rulescore` generator (`internal/generator/rulescore`) writes the
project's rules crate, `rules/rust/<schema>`, named
`<rust_crate_prefix><schema>-rules`. It depends on the core's crates by
path at the `[paths]` key `rules_behaviors_rust` and its siblings, and on
each composed behavior's crate by its path in the project. Its `core()` is
the core's behaviors with each composed one added, and it exports the
core's ABI over them: the static archive the Go binding links in the
stock one's place (`scripts/rules-archive.sh --crate <crate> --out
<dir>`), and the wasm32 module `@superschematic/rules` loads when a host
names it. A schema whose tables compose the core's behaviors alone gets
no crate: the stock core runs them. The generator claims no output
directory, so the build cache does not store the crate, and it removes a
crate an earlier build wrote when the schema needs none.

A behavior is declared once, in a JSON file beside the Go package that
registers it, which embeds it and passes it to `RegisterBehavior`. Its
shape is `BehaviorDeclaration`:

| Key | Meaning |
| --- | --- |
| `name` | bare (`Workflow`) for a core behavior, `<extension>.<Name>` for an extension's |
| `description` | what the behavior adds |
| `configSchema` | the JSON Schema of the config a type gives the behavior; absent, the behavior takes none |
| `createParamsSchema` | the JSON Schema of the parameters a create gives the behavior for the new instance, which development mode hands it on a create (D117, #590): an object schema whose `additionalProperties` is `false` or a schema; absent, a create gives it none |
| `requires`, `conflicts` | behaviors a type that lists this one must also list, or may not |
| `fields` | the fields it adds: `name`, `description`, `volatile`, true for a field that can move without an event of its own instance, `perReader`, true for a volatile one whose value is the caller's, `type`, the column it takes on a table (below), and `optional`, true for the value field of a behavior that does not set it when a row is created (Reconcile's `observed`, D104), whose anchor field the loader then adds not required, its column taking NULL; `RegisterBehavior` refuses `optional` on any other field, every one of which is optional on a table already, on a volatile one, and on a behavior whose package is not `registry.RulesPackage`, an extension's among them, a rule kept from the engine's declaration parser (D103, #587) |
| `value` | the field that holds the behavior's value when a type carries it on a field (D103): one of `fields`, which takes the anchor field's name and column; absent, the behavior cannot be anchored on a field |
| `tables` | the sub-tables it keeps per row on a table that composes it (D103): each `name` (camelCase, unique among its tables), `description`, `key`, the field whose value keys a row within its row, of type `string`, and `fields`, each typed, the key among them and none named `id`; the loader adds each as a child table of the row, deleted with it, which only the behavior's operations write |
| `armsDeadlines` | true for a behavior that arms deadlines: a table that composes it gets a deadline queue, `<Type>Deadline`, which an API's `@behaviorWorker` runs (D103) |
| `hearsChanges` | true for a behavior that hears the writes of its table's rows: a table that composes it gets a change queue, `<Type>Change`, which its change trigger writes on every insert, update and delete, whoever makes it, and an API's `@behaviorWorker` runs (D103) |
| `purges` | the names of the deadlines it arms that purge a soft-deleted row (#1360): the only ones a deleted row keeps, each of which deletes the row for good when it falls due. `RegisterBehavior` refuses it on a behavior that does not say `armsDeadlines`, or whose rules are declarative |
| `operations` | the operations it adds: `name` (camelCase), `description`, `paramsSchema` (an object schema with `"additionalProperties": false`), `resultSchema`, `writes`, `scope` (`instance`, the default, `schema` or `namespace`), `beside`, `log`, `asks` and `level` (below), and `invocationPolicy`, a value of the registry's policy (section 3.15) or absent for its default |
| `events` | the events it emits about a row (D104, `superschematic_rules::Cx::emit`): each `kind` (camelCase, unique among its events), `description` and `payloadSchema`, an object schema with `"additionalProperties": false`; a table that composes it gets an event queue, `<Type>Event`, whose messages an API's `@behaviorWorker` hands to a method of the API's `Workers`, one per kind (`ProblemWakeUpsSchedulesRun`). The core refuses an emit of a kind its declaration does not list. `RegisterBehavior` refuses the member on a behavior whose package is not `registry.RulesPackage`, an extension's among them, a rule kept from the engine's declaration parser (D103, #587) |
| `contracts` | the contracts between behaviors it implements or asks (D104): each `name`, one of `registry.Contracts` (`Capacity`), `role`, `implements` (the behavior answers the contract's queries about a row, `superschematic_rules::Behavior::answer`) or `asks` (it asks them of the type's other uses, `View::ask`), and `description`. The core finds a type's implementers by these, never by a behavior's name: Budget implements `Capacity` (`hasRoom`, whether a row has room in every meter now), and Pool asks it. `RegisterBehavior` refuses a name it does not list, another role, a name given twice, the member on an extension's behavior, and `asks` on a behavior whose package is not `registry.RulesPackage`; `implements` is taken on any core package's behavior, as the engine's declaration parser took it (D103, #587) |
| `signals` | the messages about an instance development mode delivers to the event streams open on it and keeps nowhere (D77): `name` (camelCase, unique among its signals), `description`, `paramsSchema` (the JSON Schema of its data) and `access`, who may send it: `read` or `write`, a caller the policy lets read or write the schema, or `operation`, the behavior's own operations alone |
| `preconditionSchema` | the JSON Schema of the entry a caller sends for the behavior in the preconditions of an update, a delete, a restore or an operation, which the behaviors' core checks and hands to the behavior's guard: an object schema with `"additionalProperties": false`; absent, the behavior takes none |
| `vetoes` | the codes its refusals carry, each `code` (lowercase snake case, at most 64 characters) and `description`; the behaviors' core refuses a veto whose code is not listed |

An operation's `scope` says what a call names: `instance`, one instance
by id, or `schema`, the schema as a whole with no instance, which
development mode serves at `POST /namespaces/{ns}/schemas/{name}/operations/{op}`
and as a tool that takes its parameters and no `id` (D16, amended); or
`namespace`, the behavior's own tables across every schema of a
namespace that composes it, with no instance and no schema, which
development mode calls by the behavior's name, at `POST
/namespaces/{ns}/behaviors/{behavior}/operations/{op}` and as a tool of
the behavior's (D77). A namespace operation sets neither `beside`
nor `log`. `RegisterBehavior` refuses any other value. On a table the
behaviors' core runs an operation whose scope is `schema` as the table's
command without a row (D104: Lease's
`expireHolder`, Pool's `pick`), which reads the table's rows and writes a
row only by calling an operation of that row's; `@behaviorOperations`
serves it at `POST <table>/<member>/<operation>`, with no key, and the
layout marks it `table`. A `namespace` operation the core does not run,
and `@behaviorOperations` warns of it and leaves it out.

An instance operation that writes may say `"beside": true`: it writes
only its behavior's own tables and columns, so an engine moves no
sequence of the instance for it, asks no other behavior's guard, and
appends an operation event of no sequence; with `"log": false` it
appends none (D77). `RegisterBehavior` refuses a beside
operation that does not write or has scope `schema`, `"log": false` on
one that is not beside, and a behavior with a beside operation and a
field that is not volatile. A beside operation
with `"log": false` that writes only its caller's own state, a read
marker, may say `"asks": "read"`: an engine asks the access policy
`read` for it rather than `write`. `RegisterBehavior` refuses any other
value of `asks`, and `asks` on any other operation.

An instance operation may say the `level` its caller needs on a row of a
table whose `@audience` lists levels (#1324): `read`, `comment` for one
that adds beside the row, as a comment or a proposed change does, or
`edit`. Without it, one that writes needs `edit`, and one that reads, or
says `"asks": "read"`, needs `read`. A table that does not list the level
asks for the next one it does, and its `operationLevels` may name another.
On any other table the level says nothing: an operation that writes needs
a row its caller may write. `RegisterBehavior` refuses any other value,
`level` on an operation of the schema or a namespace, and `read` on one
that writes and does not say `"asks": "read"`.

A field carries a name, a description and whether it is volatile. On a
General schema's type it needs no type: its type can depend on the
behavior's config, and the loader needs only the name to refuse a
collision. On a table, which a field-anchored use keeps (D103), each field is a column, and
its `type` says which: a builtin (`string`, `number`, `boolean`) or a
scalar of the registry's catalog, which the generators map as an own
field's; a date-time scalar is epoch milliseconds in the core. Finalize
refuses a type that is neither, and `RegisterBehavior` refuses a type on a
volatile field and a `value` that names no field. A volatile field
(`"volatile": true`) can move without an event of its own instance: it
is computed when the instance is read, from other instances, the clock
or the config, as `Rollups.values` and `Dependencies.blocked` are. No
event records such a move, so `Reactions`' `changes`, which hears a
field through its instance's events, refuses one (D56). A volatile field
whose value is the caller's, not the instance's, as Comments' `unread`
is, also says `"perReader": true` (D77): an engine computes it at each
read for that reader, and leaves it out of every event and of the moves
a referring behavior hears. `RegisterBehavior` refuses `perReader` on a
field that is not volatile.

`RegisterBehavior` rejects what section 3.2 lists. The name after the dot
follows the bare-name rule (`^[A-Z][A-Za-z0-9]*$`), and the prefix is the
registering extension's `Name()`; inside `Use` the spec's `Extension` must
be the extension whose `Register` is running, so an extension cannot
declare a core name. An operation may not be named `create`, `get`,
`list`, `update` or `delete`, which every schema has (D16), or `lookup`,
which a schema with a unique field has, or declare a scope other than
`instance` or `schema`. A `preconditionSchema` is held
to a `paramsSchema`'s rule, and a veto code that is not lowercase snake
case, or is listed twice, is refused (D16, amended). `Finalize`
checks `requires`, `conflicts` and the invocation policy values, since the
policy is fixed only once every extension has registered.
`Registry.Behavior(name)` returns a registered `Behavior`: the declaration,
the registering extension, the package and the Rust crate that implement
it, `ConfigRequired()` (its config schema rejects `{}`) and `ValidateConfig`.

An operation's `paramsSchema` sets `"additionalProperties": false`, so its
parameters are exactly the ones it declares. An engine runs a behavior's
guards and the operation's handler on the same validated object, and a
key a guard does not know, such as an alias of a parameter it checks,
could otherwise reach the handler unchecked. `RegisterBehavior` refuses
any other value, or none, in the engine's words: `behavior
<B> operation <op> paramsSchema must set "additionalProperties": false,
so its parameters are exactly the ones it declares`. The value must be
`false` itself: a schema that closes the object another way, with
`unevaluatedProperties: false` or `additionalProperties: {"not": {}}`, is
refused too.

A `createParamsSchema` is an object schema too, but its
`additionalProperties` may be a schema as well as `false`: a create's
parameters may be keyed by names the config gives, so the schema admits
keys it does not list, and checks
each one's value. `RegisterBehavior` refuses one that does not compile,
is not an object schema, or leaves further keys unchecked (absent or
`true`), in the engine's words: `behavior <B>
createParamsSchema must set "additionalProperties": false or a schema,
so no create parameter goes unchecked`. Neither the loader nor a schema
document reads it: a create gives the parameters to development mode's
handler, under `behaviors` in its body (D117, #590), and the `behaviors`
command copies it with the rest of the declaration.

In the IR a type lists its behaviors in `TypeDef.Behaviors`, a list of
`ir.BehaviorRef{Name, Config}` written after `implements` and omitted when
empty. `Config` is canonical JSON (section 4.2); a config of `{}` is
stored as none, and an absent config is checked as `{}`. The data forms
write the same list:

```json
"behaviors": [{ "name": "acme.Rating", "config": { "maxStars": 5 } }]
```

The TypeScript form is the core decorator `@behavior(name, config?)` from
`@superschematic/schema`, on a class of any kind (a `DecoratorSpec` on
`TargetType`), so a General schema needs no other authoring package. Each
use appends one entry, so several on one class keep their source order.
Its `Apply` evaluates the config as any decorator argument (section 3.4),
stores it canonically, and fails at the argument, naming the type and the
behavior, when the behavior is not registered or the config fails its
schema; a behavior used twice fails at the second use. The TypeScript
half types the config per name through `BehaviorConfigs`, an empty
interface an extension's authoring package augments, as it augments
`MCPToolOptions` (section 3.15):

```ts
import "@superschematic/schema";

declare module "@superschematic/schema" {
  interface BehaviorConfigs {
    "acme.Rating": { readonly maxStars: number };
  }
}
```

A behavior that takes no config maps to `undefined`. There is no
fallback for a name the program's augmentations do not declare: as with
an unaugmented `@mcp` key, it does not type-check, so a schema's program
must include the augmentation, through an import of the authoring package
or a `tsconfig.json` `include` entry. The registry still decides: a
declared name the binary does not register fails the load. `format
--to=ts` writes one `@behavior` per entry, in list order.

A behavior whose declaration names a `value` is also a field's type on a
DB table (D103): `status: Workflow<{ states: ["draft", "paid"]; ... }>`,
and, since D104, `observed: Reconcile<{ status: "status"; ... }>` beside a
Workflow field,
where `@superschematic/db` exports the field type under the behavior's
name and the walker knows it by the symbol's package, as it knows
`Relation`. The use's entry names the field (`{ name, field, config }`),
and the table stays a table. The walker reads the config, a type argument
of literal types, through the checker: object types, tuples, string,
number and boolean literal types and null, nested to any depth, a union of
literals (alone or as an array's element, `("a" | "b")[]`,
`Array<"a" | "b">`, or through a type alias of either) as the list of its
members in the order written, and `typeof` a constant declared `as
const`; anything else fails at the member, with its path in the config,
and so does a union of literals whose written order the walker cannot
find, since the checker's order is not the schema's. It writes no field
for the anchor: the loader adds each declared field as a column once the
behaviors' checks pass and before the rest of verify, the anchor's value
field among them, for every authoring form alike, so an index, a display
field, a projection's column and `@enqueueOnChange` name one as they name
a field of the table's own. A type's uses are its `@behavior`s, then its field
types in field order. The walker refuses, at the field, a field type on a
type that is not a DB table, one for a behavior that names no `value`, an
optional or decorated one, one inside a wrapper or a list, one a class
inherits from a base class or a trait, and a config its schema rejects;
for a behavior whose value field is `optional`, its `?` is refused in
words of its own (`whose field takes no ?: the behavior keeps it, absent
until it sets it`);
verify refuses a type that composes behaviors both ways. `format --to=ts`
writes each field-anchored use back as its field's type, after the class's
own fields, and leaves out the fields the loader added and the
`@optimistic` they imply.

A behavior the behaviors' core runs and whose declaration names no `value`
(Timers, Reactions, Constants, StateRules, Approvals, Lease, Presence,
Budget, Retries, Seats, Schedules, Pool) is implemented by a DB table as a whole (D103, D104):
`export abstract
class Ticket implements Timers<Ticket, { ... }>`, where `@superschematic/db`
exports the carrier, which resolves to the empty object type as `User`
does. Its first type argument is the table itself, and the walker reads
its second, the config, as it reads a field type's. The use's entry is
`{ name, implements: true, config }`, anchored on the type and marked
apart from a `@behavior` use, which a DB type does not take; a type's uses
list its implements uses before its field types. The loader adds a typed
declared field of the use as a column, `<storage key>_<field>`, each of
its `tables` as a child table `<Type><Behavior><Table>`, when it
`armsDeadlines`, the table's deadline queue, and, when it `hearsChanges`,
the table's change queue and its trigger, which a table also gets when
another table's Reactions hears it through a to-one relation of it. The
walker refuses it on a
type that is not a DB table, with a first type argument that is not the
table, with a config it cannot read, and inherited from a base class or a
trait; verify refuses it for a behavior the core does not run or one that
names a `value`. `format --to=ts` writes it
back in the class's heading, after `extends`, and leaves out the tables
and the queues the loader added.

The loader checks every type's list in every frontend (verify, after the
core checks and before the kind's `Verify`), and each failure names the
type and the behavior: a behavior that is not registered, one listed
twice, a config its schema rejects, a requirement the type does not list,
a conflict it does, and two behaviors that add an operation of the same
name. A behavior's field collides with nothing: an instance keeps it
under the behavior's name, apart from the type's own fields and every
other behavior's (D16, amended: a behavior's fields sit under its name),
and a string names it by its qualified name, `<behavior>.<field>`
(`Workflow.status`), which a display's `summaryFields` takes. The data-form readers
check names and configs before JSON Schema validation, with the same
wording (section 5). The strict loader in
`@superschematic/schema-runtime` checks them through the meta-schema
alone, with the same verdicts, and the schema-file TypeScript types in
`@superschematic/schema-ir` type an entry as `BehaviorRef`, with the name
and config left open.

A DB type is a table, so it takes no `@behavior`: the loader refuses
one, once per use, naming the form the behavior takes on a table,
`implements Seats<T, { ... }>` for a behavior anchored on the type and
`status: Workflow<{ ... }>` for one anchored on its value field (D103).
Nothing lowers it for you. It refuses `outputs.engine` in a schema config
too (`registry.ErrEngineOutputs`). A General schema's type composes
behaviors with `@behavior`, and development mode serves it (D117).

`generator.Run` checks once, before any generator in the pipeline runs.
An API's own type never composes a behavior: `Run` refuses it with
`generator: type <T> of API <api> composes behavior <B>, but behaviors
compose on DB tables, by implements and field types, and an API serves
their operations through @behaviorOperations (D103)`. A table that
implements a behavior or carries one on a field is refused by the first
enabled generator without `GeneratorSpec.RendersFieldBehaviors`:
`generator: <name> does not render behaviors yet: type <T> implements
behavior <B> (D103)`. So is a schema that imports such a table of a DB
service, or projects one with `@source`. The check covers core and
extension generators alike; document generators, which render their
documents, are not asked. `build --emit-ir`, `format` and `json-schema`
run no generator and accept the schema.

Of the core's pipeline generators, `types`, `sql`, `orm`, `api`, `sdks`,
`envConfig` and `rulescore` set the flag. For each type of a General
schema that composes behaviors, each language's types write
`<T>Behaviors`: what a read returns under `behaviors`, one member per
behavior that declares a field, holding those fields (Go's
`behaviors.go`, TypeScript's `types/behaviors.ts`, Rust's
`src/behaviors.rs`, Python's `behaviors.py`). The own-field type `<T>` is
unchanged: it is the instance's `data`. A table holds its behaviors'
owned fields as fields of its own, and its repositories run the
behaviors' operations through the core. `envConfig` reads the `@envVars`
class alone.

`internal/generator/behaviortypes` narrows the core's behaviors by their
configs, a Workflow's states, a Timers config's deadlines, for the types
and the repositories. An extension's behavior has no narrowing: its
fields are typed as any JSON, since a declaration names a field without
a schema.
A behavior's member keeps its exact name in the JSON; where a language's
names cannot hold it, the member takes the behavior's name in PascalCase,
each run of letters and digits capitalized and the runs joined
(`acme.Rating` is `AcmeRating`, `acme_rating` in Rust and Python), and a
Go tag, a serde rename or a Pydantic alias carries the exact name. A
config's key that names a member, a deadline's or a gate's, follows the
same rule.

The core declares its behaviors (D16), one file each in
`registry/behaviors/`, which `New` registers with no extension:
`Workflow`, `Comments`, `Revisions`, `Dependencies`, `Rollups`,
`Reactions`, `Constants`, `Variants`, `Timers`, `StateRules`, `Numbering`
and `Approvals`; the work-queue behaviors, `Lease`, `Assignment`,
`Presence`, `Blueprint`, `Budget` and `Retries`; and the commerce
behaviors (D70): `Stock`, `Calendar`, `Holds` and `Payments`.
It declares the four behaviors the behaviors' core alone implements, on a
table (D104): `Seats`, `Schedules` and `Pool`,
which a table implements, and `Reconcile`, the second behavior a field
anchors. Schedules is the first whose declaration lists `events` (`run`),
and Pool the first that asks a contract (`Capacity`, which `Budget`'s
declaration implements) and declares an operation of the table as a whole
the core runs (`pick`). Each spec names its
package (`registry.ComposablePackage` or `registry.RulesPackage`). Every binary
therefore accepts a schema that composes them, the schema-file JSON
Schema lists them, and `BehaviorConfigs` in `@superschematic/schema`
types the configs of every one a General schema composes; it names none of
`Seats`, `Reconcile`, `Schedules` and `Pool`, so a General schema's
`@behavior("Seats", ...)` does not type-check, and the agent's behaviors
catalog, which lists what `@behavior` composes, leaves them out. D103
folds four more into schema features: `Links` is a `Relation<>`,
`Search` is `@searchField`, `Queue` is `@queue` and `Branches` is
`@versioned`. Their declarations went with the engine (D103, #587): no
registry declares them, and the loader refuses each by name in every kind
and form, naming its replacement (`registry.FoldedBehaviors`). None names an invocation
policy, since a distribution's policy need not have the core's values;
each operation takes the policy's default. Every
`paramsSchema` sets `additionalProperties: false`. `Dependencies`
declares a `createParamsSchema`: a create's blockers. `Lease` declares a `preconditionSchema`, `{ token }`.
`Workflow`, `Revisions`, `Dependencies`, `Timers`,
`StateRules`, `Approvals`, `Seats`, `Schedules`, `Pool`
and every work-queue behavior list the codes of their
vetoes. `Constants` and `Variants` declare no field, operation,
parameter, precondition or code: what they refuse is an issue at a field
(`invalid_instance`), which the behavior's implementation returns, not a
veto. A config a declaration's `configSchema` accepts can still fail in
the behaviors' core, whose implementation checks what JSON Schema cannot (a Workflow transition
that names a state the config does not list, a Workflow outcome for a
state a transition leaves, a gated state of `Dependencies` that is not a
state of the type's Workflow, a gate of `Approvals` on a state the
Workflow lacks, a `Timers` deadline that starts at a field whose values
are not date-times, or a rollup whose linked schema has no such link,
say). The table below has each behavior's config, fields and
operations. The behaviors' core runs them with no extension linked (D10;
D103, #587), their operations served by a table's API and by development
mode, over HTTP and as MCP tools, like any behavior's.

| Behavior | Config | Fields | Operations |
| --- | --- | --- | --- |
| `Workflow` | `states`, `initial`, `transitions` (`from`, `to`, `permission`), `outcomes` (by terminal state: `success`, `failure` or `neutral`); required | `status`, `enteredAt` | `transition` |
| `Comments` | `maxBodyLength`, `editWindowMs`, `blocks` (`ref`, `action`), `moderatePermission`, `pinPermission`, `resolvePermission`, optional | `messages`, `lastMessageAt`, `threads` (all volatile) | `post`, `edit`, `deleteMessage`, `purge`, `react`, `unreact`, `pin`, `unpin`, `resolve`, `reopen`, each beside the instance (D77), and `listMessages`, `getMessage`, `listEdits`, `listReactions` |
| `Revisions` | `fold` (`quietMinutes`), `keep` (`days`), `review` (`permission`), all optional | `revision`, `pendingProposals` | `listRevisions`, `getRevision`, `nameRevision`, `restoreRevision`, `propose`, `approve`, `reject`, `listProposals` |
| `Dependencies` | `schemas`, `gatedStates`, `satisfiedBy`, optional; requires `Workflow` | `blocked` | `addBlocker`, `removeBlocker`, `listBlockers`, `listDependents` |
| `Rollups` | `rollups` (by name: `schema`, `link`, `function`, `field`, `gatedStates`, `outcomes`); required | `rollups` | none |
| `Reactions` | `rules` (each a `when`, `enters`, `changes` (`field`, `to`, `from`), `allTerminal`, `anyTerminal`, `holds` or `revised`, and a `then`, `transition` and `link`); required; requires `Workflow` | none | none |
| `Constants` | `fields`, `permission`; required | none | none |
| `Variants` | `field`, `by`, `types` (by a value of `by`, a type of the document); required | none | none |
| `StateRules` | `states` (by a state of the type's Workflow: `required`, `frozen`, a list or `all`), `permission`; required; requires `Workflow` | none | none |
| `Approvals` | `gates` (by state of the type's Workflow: `count`, `permission`, `from`, `excludeCreator`), `resetOnChange`; required; requires `Workflow` | `gates` | `signOff`, `withdrawSignOff`, the read-only `listSignOffs` |
| `Numbering` | `format`, `scope` (`link`), `reset` (`yearly`); required | `seq`, `label` | `assignNumber` |
| `Timers` | `deadlines` (by name: `start`, one of `create`, `enters`, `field` and `write` (#813), `afterMs`, `then` (`transition`, `from`), `until`, one of `leaves` and `enters`), `sweepMs`, `permission`; required; `Workflow` for `enters`, `then` and `until` | `deadlines` | `fireTimer`, `resetTimer`, `snoozeTimer` |
| `Lease` | `ttlMs`, `heartbeatMs`, `sweepMs`, `maxHoldMs`, `maxHoldField`, `onExpiry` and `escalate` (`transition`, `from`), `maxExpiries`, `exempt`, `requireToken`, `acquirePermission`, `overridePermission`, `directPermission`, `directOn` (`revised.link`, `name`, `data`); optional; a `preconditionSchema`, `{ token }` | `lease` | `acquire`, `heartbeat`, `release`, `expire`, `direct`, `acknowledge`, `resetExpiries`, and `expireHolder`, of scope `schema` |
| `Assignment` | `permission`, optional | `assignee` | `assign`, `unassign` |
| `Presence` | `ttlMs`, `principalField`, `onMissed` and `onBeat` (`transition`, `from`), `releaseLeases`, `sweepMs`; required | `presence` | `beat`, `miss` |
| `Blueprint` | `schema`, `parentLink`, `keyField`, one of `steps` (by key: `after`, `when`, `data`) and `from` (`link`, `field`), `copyFields`, `copyLinks`; required | `blueprint` | none |
| `Budget` | `meters` (by name: `limit` and `limitField`, `reserve` and `reserveField`, `scope`, `reset`), `limitPermission`, `onExceeded` (`direct`), `escalate` (`transition`, `from`); required | `budget` | `reserve`, the read-only `checkReserve`, `recordUsage`, `settle`, `setLimit`, `reserveFor`, `settleFor`, `recordUsageFor` |
| `Retries` | `classes` (by name: `attempts` and `hint`, or `terminal`), `totalAttempts`, `limitsField`, `limitsPermission`, `keepBest` (`minDelta`, `neverRegress`), `stuckAfter`, `resultField`, `exhaustedState`, `from`, `permission`; required; requires `Workflow` | `retries` | `recordAttempt` |

`Dependencies` and `Rollups` reach other instances (D16, amended): a
blocker or the instances a rollup reads are instances of the schema a
config names, which the loader does not resolve; the behaviors' core
looks the name up when an operation runs or a field is read, and checks
a rollup's schema and link when the schema is defined. `make cli-smoke`
loads `fixture-cross-instance-json`, whose type composes `Dependencies`,
and `fixture-rollups-json`, whose type rolls up its tasks, with the core
binary, and their TypeScript twins in the tsreader fixtures load to the
same IR.

`Reactions` declares a config and nothing else: the behaviors' core
applies its rules to each write of a row, which the table's change queue
hands it after the commit and the API's behavior worker runs (D16,
amended; D103), and the core checks a rule's relations, fields and
states when the schema is defined, since it sees the type's Workflow and
relations. `make cli-smoke` loads
`fixture-reactions-json`, whose projects start, finish and fail their
parent, and its TypeScript twin loads to the same IR.

`Approvals` names states of the type's Workflow, each gate's and the
states it is gated from, which the loader does not check: the
behaviors' core does, when the schema is defined. `make cli-smoke` loads
`fixture-approvals-json`, whose expense claims wait for sign-offs before
they are approved and paid, and its TypeScript twin loads to the same IR.

`Numbering` names a link of the type (`scope`), which the
loader does not check: the behaviors' core refuses one that is not a
required, single-valued link, a format outside its tokens and a yearly reset whose
format prints no year, when the schema is defined. It declares no veto
code: nothing it does after the define is refused. `make cli-smoke`
loads `fixture-numbering-json`, whose invoices are numbered per project
and per year, and its TypeScript twin loads to the same IR.

`Timers` names states of the type's Workflow and an own field, which the
loader does not check: the behaviors' core refuses a state the Workflow
lacks, a field whose JSON Schema format is not `date-time`, and a deadline that
names a state on a type without `Workflow`, which a declaration's
`requires` cannot say, since a field deadline needs none, when the
schema is defined. The core arms its deadlines, and the API's behavior
worker runs each one as it falls due (D16, amended; D53, D103). `make cli-smoke` loads `fixture-timers-json`, whose support
requests are escalated or resolved when nobody moves them in time, and
its TypeScript twin loads to the same IR.

`Lease`, `Assignment`, `Budget` and `Retries` name the type's fields
(`maxHoldField`, `limitField`, `reserveField`, `limitsField`,
`resultField`), its Workflow states (`onExpiry`, `escalate`,
`exhaustedState`, `from`), its Links
links (a meter's `scope`, whose target schema must compose `Budget` with
the meter) and its other behaviors' operations (`exempt`), which the
loader does not check: the behaviors' core does, when the schema is
defined. So do `Presence` (`principalField`, its states, and the schemas
of `releaseLeases`) and `Blueprint` (the child schema, its links and
fields, and this type's fields its steps read). `make cli-smoke` loads
`fixture-workqueue-json`, whose jobs compose the first four and whose
workers, batches and steps, one type a file, compose the other two, and
its TypeScript twin loads to the same IR.

A DB table that implements `Lease`, `Retries`, `Presence` or `Budget`
(D104) is checked by the loader instead, in the core's words
(`verify/behaviors_lease.go` and its siblings): the fields a config names
are own fields of the type its rule needs, the states the Workflow's, a
meter's `scope` a to-one relation whose target implements `Budget` with
the meter, and each `releaseLeases` table one that implements `Lease`.
The members only a table takes (each config's `status`, Lease's
`exemptCallers`, Retries' `backoff`, `retryInto`, `then`, `giveUpAfterMs`,
`window` and `keyField`, Presence's `ttlByState`, Budget's resets but
`daily`, its `window` and `observePermission`) are the core's alone.
Lease's and Presence's `sweepMs`, how often a sweep ran before the
behavior worker ran each row's deadline as it falls due, and Lease's
`directOn` are refused on a table. Retries' `resultField` names an own
field, which a kept attempt's result is written to through an update of
the row (#588), and its `limitsField` may be of a `@jsonField` class,
whose fields the loader holds to the config's caps (#1260). Each use
`exemptCallers` names is another of the table's whose config arms a
deadline, as Retries' does by `then` and Reconcile's by `staleAfterMs`.

`Seats` and `Reconcile` (D104) are checked by the loader alone, in the
core's words (`verify/behaviors_seats.go`, `behaviors_reconcile.go`): a
seat's `fromField` is an own field that holds a subject, an `onFull` needs
a `max`, an `acquireOnly` a Lease on the table, a Workflow transition's or
a StateRules state's `by` entry `seat:<name>` names a seat of the table's
Seats, and Reconcile's `status` names a Workflow of the table, whose
states hold its `unreachable` as the core's define check does. `Schedules`
is too (`verify/behaviors_schedules.go`): `minMs` within `maxMs`, a
`timeZone` with cron among its `kinds`, `retry`'s outcome one of
`outcomes` and its `afterMs` within the bounds, `status` with `endOn`, and
`endOn`'s states those of the Workflow it reads; the zone's name is the
core's to check, at the table's first command, since the build links no
zone database.
`Pool` is too (`verify/behaviors_pool.go`): `order` a field of the table
and a number one (`number`, `Generic.Int64` or `Generic.Float64`), in the
core's words, and not an owned field, a relation, an audit field, a list
or a field encrypted at rest. A
DB type that composes any of them with `@behavior` is refused, as any
`@behavior` on a DB type is, naming the table form
(`implements Seats<T, { ... }>`); a General schema's type composes them
with `@behavior`, and development mode serves them (D117).

acme declares `acme.Rating` and types its config in
`packages/schema/src/behaviors.ts` (section 10);
`internal/registry/registrytest` declares two, `acme.Stock` and
`acme.Audited`, which requires it, with a TypeScript fixture and its JSON
and YAML twins.

The code that runs a behavior is Rust on the behaviors' core, which
carries the same declaration: the core's own crates for the core's
behaviors, an extension's rules crate for its behavior (its
registration's `Rules` crate), or none for a declarative behavior, whose
declaration states its rules in the vocabulary the core interprets (D103,
#587). The core checks what a declaration cannot state when a layout is
defined.

`superschematic behaviors --out <dir>` copies the declaration there: one
canonical `<name>.behavior.json` per behavior the binary registers
(`--extension <name>` keeps one extension's, `--package <npm name>` the
ones whose registration names that package), and
`--check` fails, naming each file, on a copy that differs, is missing or
has no behavior. It is a command of the binary rather than a tool in the
core module, as `internal/tools/scalarcatalog` is, because an extension's
declarations are registered only in its own binary: an extension's copy
comes from it, `acme-schematic behaviors --extension acme` for acme's,
whose acme.Rating no crate implements, so acme keeps no copy. The core's
copies come from
the core binary, all of them into the behaviors' core's crate: `make
behaviors` writes `runtime/engine/rust/rules-behaviors/declarations` with
no `--package`, and `rules-behaviors` reads the copies of the behaviors it
implements in place (D103, #587; the engine's crates carried their own
packages' copies until the engine went), and `make behaviors-check`, part
of `make test` and CI's go-lint job, fails on a stale copy. The copy is canonical, not the source bytes:
the declaration's keys in `BehaviorDeclaration`'s order, each JSON
Schema's object keys sorted (`createParamsSchema` and `preconditionSchema`
included), two-space
indents and a final newline, so it changes only when the declaration
does.

### 3.17 TaskResolverSpec

The Tasks kind (D203) declares the work a commit of a repository needs:
a class per task, `@task` from `@superschematic/tasks`, with its command,
its inputs, the outputs of other tasks it uses, the tasks it follows and
the outputs it declares. The kind's generator, `tasks`, writes the task
file (the public `tasks` package holds its shape and its JSON Schema), a
build-all hook installs it where the service's config says, and `tasks
plan` gives every task of a commit an input key. The docs site's Tasks
guide walks all of it; this section and the next are the two seams.

```go
type TaskResolverSpec struct {
    Kind      string
    Extension string
    Spec      json.RawMessage
    Resolve   TaskResolveFunc
    ForPlan   func() TaskResolveFunc
    UnitsSpec json.RawMessage
    Units     func(TaskUnitsRequest) ([]TaskUnit, error)
}
```

`TaskResolveFunc` is an alias for
`func(TaskResolveRequest) (TaskResolution, error)`. Every resolver supplies
`Resolve`. A resolver can also supply `ForPlan` to share parsed inputs across
requests in one plan. The planner calls this factory once for each kind it
uses. The function must return the same paths, values and errors as
`Resolve`. Allocate any mutable state inside the factory. The next plan
can have different contents at the same paths.

A resolver turns one kind of input into tracked files of a commit. `Kind`
is the registry key and the `kind` an input names. `Spec` is the JSON
Schema of the input's `spec`; nil means the kind takes none. The kind's
verification holds every input of a schema to it, and the plan holds
every input of a task file to it again, since a file may be edited by
hand. `Resolve` receives a `TaskResolveRequest`: `Tree`, the commit, as a
`TaskTree` (`Entries`, sorted by path, each a `TaskTreeEntry` with its
path, its mode and its object id; `Entry`; and `Read`, which returns a
tracked file's bytes and refuses a submodule and a file over 1 MiB),
`Task`, the task's name for errors, and `Spec`. It returns a
`TaskResolution`: `Paths`, the tracked files the input covers;
`Generated`, each path a manifest or source names that the commit lacks;
and `Values`, each a `TaskValue` with a name and bytes, for the part of
an input that is what a tracked file says and not the file's bytes. A
resolver that gives a file's value leaves the file out of `Paths`. The
`schema` resolver gives one, the naming file's: the document's tables
and keys in one order, with `[deps]` left out, so a comment or a layout
changes no key.

The rules of a resolver are part of the seam, since the keys it feeds
decide what a forge reuses and it runs on a commit somebody else may
have written:

- It reads tracked files only, through `req.Tree`. The plan runs before
  anything is generated, and the output root is not tracked.
- It runs no build tool and starts no process. `cargo metadata` fails
  when a path dependency has not been generated, so a Cargo resolver
  parses `Cargo.toml` files.
- It uses no network and executes nothing the tree holds.
- It is pure: one tree and one spec give one answer.

`tasks plan --sandbox` enforces the second and third rules, and the
first for the machine's files (`internal/tasks/sandbox_linux.go`). The
plan reads the commit's tree and starts the one git process that serves
blobs, and then installs a seccomp filter on every thread of the
process. From there the kernel refuses it a new program, a socket, and
a file opened, created, renamed or removed. A resolver that reads the
checkout fails the plan with the kernel's refusal, where without the
sandbox it would have keyed a task on bytes no commit holds. The filter
is a guard against drift and not a jail: the plan command is trusted
code either way. It is Linux's, on amd64 and arm64, and the flag fails
anywhere else. A plan resolves each kind and spec once, however many
tasks name it, and `--profile` writes what each kind cost.

A path in `Generated` must be covered by a `paths` output of a task the
resolving task `uses`. The plan fails otherwise, with the path, the
manifest that names it, and the edge to add when some task's output
covers it. So a file a build writes never enters a key as a file: it
enters through the key of the task that wrote it.

The digest of an input is the SHA-256 over the sorted lines `<mode>
<path> <object id>` of its `Paths`, with a line `value <sha256> <name>`
for each of its `Values`. A file's line starts with its mode, which is
digits, so no value's line is a file's. It is a second convention beside the
build cache's `TreeDigest` (section 7.4), not the same one: `TreeDigest`
hashes a working tree's contents with no git and sees untracked files,
which the build cache needs, and a plan must be a function of a commit.

A resolver reads a tree by directory and by pattern with
`registry.TaskEntriesUnder` and `registry.MatchTaskPaths`, and the
pattern a task names files by is the public `tasks` package's
(`tasks.Covers`), which a runner that stores an output reads too.

The official `extensions/resolvers`, which the installed binary links,
registers four: `go-module`, `rust-crate`, `js-package` and `image`.
Each names a unit by the directory of its manifest and resolves to the
unit's files, without the units nested in it, and to each unit of the
repository its manifest names, with the workspace's manifests and
lockfiles. Each parses manifests and runs nothing, and reports a
replaced module, a path dependency, a workspace member or a `COPY`
source the commit does not hold as generated. `js-package` follows a
tsconfig's project references, and reads the workspace's lockfile to
tell a generated member, by its directory, from a package of the
registry. `image` applies the ignore file BuildKit would read. They are
an extension's
and not the core's because which toolchains a repository builds with is
the repository's (D10); their specs are typed in `@superschematic/tasks`
all the same, since the installed binary carries them.

The core registers `path` and `schema` (`internal/tasks/resolve.go`).
`schema` resolves a schema service, named by its name or by its handle,
which `@task` records as an identity and keeps as the name, to a static
set found from tracked text: its directory, the directory of each service of its schemas root
it names by directory name or package name, transitively, the root's
files that belong to no service, and the naming file's `[cache] inputs`.
It leaves out the directory names the build cache leaves out of a
service's digest, which `SkippedDirs` lists and a test holds equal to
the build cache's, and the naming file's `[deps] copy`: what a build
writes cannot change what a service generates. `tasks reach` measures
the set on a repository's history: of the commits that changed a
schemas root, how many changed every service's input, some and none.
The build cache's own key for a service holds more than a commit can
give: depfiles the build writes, tool versions of the machine and a
stack's checkout path (section 7.4). The task file's image digest stands
in for the tool versions, the task file's bytes hold no path of a
machine, and `tasks inputs` checks the static set after a build against
the depfiles, so a build fails by name when it read a file the set
lacks. The check is a command of its own: a schemas root with no Tasks
service never runs it.

### 3.18 TaskSectionSpec

```go
type TaskSectionSpec struct {
    Name      string
    Extension string
    File      json.RawMessage
    Task      json.RawMessage
    Verify    func(req TaskSectionRequest, r VerifyReporter)
}
```

A task section is a part of the task file that one forge owns and
reads. The test for what is core is what the core computes with: the
task graph, the inputs, the key and the plan. It computes nothing from a
forge's tiers, triggers, reuse scopes, trust classes, runner placement,
resources or timeouts, so those are a section's and no core field.

`File` is the JSON Schema of the section's part that belongs to the
file, which `@tasks({ sections: { <name>: ... } })` holds, and `Task`
the schema of its part of one task, which `@task` holds. A section gives
one or both; a part it does not have is refused. The kind's verification
holds each part to its schema and then calls `Verify` with a
`TaskSectionRequest`: `File`, `Tasks` by task name, and `Names`, every
task of the schema, so a section can require a part of each. The
generator copies the parts into the file under `sections.<name>` and a
task's `sections.<name>`, in canonical JSON, and the core reads nothing
in them. No section enters a key. A reader skips a section it did not
register.

A forge with no extension registers its section as data: the naming
file's `[tasks.sections.<name>]` names the two JSON Schema files,
relative to the schemas root, and `generator.Assemble` registers it with
no `Verify`. The schemas' bytes are part of the naming value, so the
build cache keys on them. The rules a JSON Schema cannot say are then
the forge's to check when it reads the file.

acme registers `acme` (`examples/acme-schematic/ext/tasks.go`): tiers
with a budget each, and each task's tier and timeout, with a `Verify`
that holds every task to a declared tier and its timeout to the tier's
budget. Its test `TestAForgeReusesWorkByKeyAcrossCommits` is the reader
that proves the file usable: a forge in miniature that decodes the
committed file with the public `tasks` package, runs `tasks plan`
across commits and reuses each pass by its key.

The Stack kind's generated workflow (D47; `docs/stack-model.md`,
section 11.3) and a Tasks schema are two models, and they are not
merged. A stack's workflow says how one forge deploys one stack. A task
says what work a commit needs, for any forge. They meet when a deploy
uses an image a task produced.

A CI renderer renders either. `CIRendererSpec.RenderTasks` receives a
`CITasksRequest`, the service's name, its task file and the path the
file is committed at (`TaskFile`, "" for a service that installs none),
and returns the workflow's files; `Render` is the stack's, and a renderer gives one or
both. A Tasks service opts in with `outputs.tasks.ci.<renderer>`, and
the `tasks` generator writes the files under
`<out>/tasks/<service>/ci/<renderer>/`, with a manifest of where each
installs, which the `tasks-install` hook reads. `RenderTasks` is pure
and reads no release: the workflow is committed, `tasks --check` holds
it current, and a file that changed with the binary's version would be
stale after every upgrade.

The core's `github` renderer has one (`internal/generator/cigen/
github_tasks.go`, D203, #692): a job per task, both edges as `needs`, a
paths output carried as an artifact, and a value or an image output as
a job output. What is GitHub's is a section it registers, `github`: the
triggers, the permissions, the runner and the repository the image is
pulled from, and each task's runner, timeout and condition. So the
renderer is a reader of the task file like any forge, and the core
holds no trigger. The workflow runs every task on every run unless the
section holds `reuse`. With it a first job runs `tasks plan --keys` in
the file's image, and each task that has a key looks for a pass under
it in GitHub's cache before it runs, keeps the pass it makes, and hands
on its outputs either way. What may read a pass is the cache's own
rule: a pull request's runs read their own entries and the default
branch's, so a change leaves no pass for the branch it lands on.

### 3.19 CapabilityProfile

```go
type CapabilityProfile struct {
    Name      string // in diagnostics: "hosted"
    Extension string

    Kinds        []string // "DB", "API"
    Decorators   []string // without the @: "table", "rest"
    TypeWrappers []string // "Validate", "Relation"
    Behaviors    []string // "Workflow"
    Bundles      []string // "Reservation"
}

func (r *Registry) RegisterCapabilityProfile(p CapabilityProfile) error
func (r *Registry) CapabilityProfile() (CapabilityProfile, bool)
```

Everything else in the registry adds. A capability profile narrows: it is
the one allowlist of the core's kinds, decorators, type wrappers, behaviors
and bundles a schema may use in the binary that registers it. A platform
that embeds superschematic as a curated schema language registers one, and
the loader, `superschematic catalog` and `superschematic json-schema` all
read it, so the binary teaches what it accepts. A `CheckSpec` alone would
refuse the same schemas and leave the catalog and the JSON Schema listing
what it refuses.

The rules:

- **Every category is an allowlist.** An empty or nil category allows none
  of the core's constructs of that category. This is not the convention of
  the `Kinds` lists of the other specs, where nil means no restriction: a
  profile exists to narrow, and a category left out by mistake must not
  open all of it. A profile that means to allow a whole category lists it
  from the enumeration below.
- **A profile narrows the core alone.** A kind, a decorator or a behavior
  an extension registered is always allowed: whoever assembles the binary
  linked the extension. A profile may list such a name, which changes
  nothing, so a profile built from the enumeration is valid.
- **A name is the construct's, whatever it sits on.** A decorator's name
  covers every target and authoring package the core registers it for:
  `key` is a field's key in a DB schema and a class's in a MemoryStore
  one.
- **A bundle's parts are the bundle's.** A profile that allows
  `Reservation` need not list the behaviors it expands to, and a profile
  that lists those behaviors and not the bundle refuses the bundle.
- **One profile per registry.** A second `RegisterCapabilityProfile` is an
  error that names both, and `Finalize` returns it as well, so two
  extensions that each bring a profile fail at assembly even when a caller
  drops the error.
- **Every name is registered.** `Finalize` checks the names once every
  extension has registered, so the order of `Use` does not matter, and
  fails on a profile that names anything else or that leaves no schema
  kind:

  ```
  registry: capability profile "hosted" names constructs that are not registered: kinds "Batch", "Web"; decorators "zebra"; type wrappers "Wrap"; behaviors "Nope"; bundles "Pack"
  ```

With no profile registered nothing changes: no check runs, and the
catalogs and the JSON Schema are the bytes they were.

**Enumeration.** The registry lists what a profile may name, each list a
sorted copy, before and after `Finalize`:

| Category | Helper |
| --- | --- |
| kinds | `Kinds()` |
| decorators | `DecoratorNames()`, each name once |
| type wrappers | `TypeWrapperNames()` |
| behaviors | `BehaviorNames()` |
| bundles | `BundleNames()` |

The type wrappers are the generic aliases the TypeScript frontend reads
from a field's, an argument's or a result's type, and `Variant`
(`registry/type_wrappers.go`). The frontend reads each itself, so an
extension registers none, and a test of the frontend holds the list to the
names it reads. A behavior written as a field's type (`Workflow<{ ... }>`)
is a behavior, not a wrapper. The classes a schema extends or implements
(`Authenticated`, `Trait<T>`, `Mergeable`, the user model's traits) are
outside a profile; a `CheckSpec` holds a policy on those.

The helpers are what a downstream exhaustiveness check needs: a test that
walks them and fails on any name the platform has neither allowed nor
decided against, so an upgrade that adds a core construct fails the
platform's CI until someone classifies it. Until then the construct is
closed, since the profile does not list it.
`registry.TestDownstreamExhaustivenessCheck` is that test, run against a
core that gains a decorator, a behavior and a kind.

**Enforcement.** The verification pass holds a loaded schema to the
profile (`verify.CheckCapabilityProfile`), for every frontend, and the
loader runs it before it expands a schema's bundles and behaviors, so
nothing is built from a prohibited construct. A finding names the profile
and the construct, at the file that holds it:

```
service depot: schema kind DB is not allowed by capability profile "hosted" (allowed kinds: API, General)
src/depot.schema.ts: type Agent: field status: behavior Workflow is not allowed by capability profile "hosted"
src/depot.schema.ts:21:1: @index is not allowed by capability profile "hosted"
src/depot.schema.yaml: types.Agent.fields[rollout].relation: type wrapper Relation is not allowed by capability profile "hosted"
```

A kind, a behavior and a bundle are in the IR, and the pass reads them
there: the service's kind, the kind of each service the schema references
(`ir.Schema.References`), each type's bundles, and each type's behaviors
but the ones a bundle added. A decorator and a type wrapper are not in the
IR under their names, so the readers collect each use, as they collect
import sites, and hand them to the pass (`verify.Input.CapabilityUses`):

- The TypeScript frontend records each core decorator it dispatches and
  each wrapper it resolves, at its line and column, in the service's own
  files. A class another service declares, which the frontend resolves for
  a `@source` view or a relation, is held to the profile by that service's
  load.
- A data form has properties in place of decorators and wrappers. The
  loader walks each decoded document (`schemafile.CapabilityUses`) and
  reports each property that core constructs write, at its path in the
  document. `internal/loader/schemafile/capabilities.go` holds which
  properties each one writes: a core decorator writes the property of its
  name on its target's node unless the file lists another (`@table` writes
  `sqlName`, `@job` an entry of the document's `jobs`), and a type wrapper
  writes the ones listed for it.

The data forms cannot tell two constructs that write one property apart,
so a property stands when the profile allows any construct that writes it:
`jsonField` (`@jsonField`, `JsonField<T>`), `secret` (`Secret<T>`,
`Encrypted<T>`), `encrypted` (`@encrypted`, `EncryptedField<T>`), an
argument's `isQuery` (`QueryParam<T>`, `SearchQuery<T>`, `SortBy`), the
`serviceCallers` and `middleware` objects, and the document's `workers`
and `memoryStoreDeclarations`. A field's `relation` is the exception. The
loader reads whose it is from the field's type: `Relation<T>`'s names a
table, and `ForeignKey<T, Target, C>`'s is that of an ID. The JSON Schema
takes the property when the profile allows either. Three constructs have no
property of their own there, so a profile that prohibits one holds in TypeScript alone:
`@auth`, whose property an operation set that extends `Authenticated`
writes too; `@behavior`, whose uses are the type's behaviors, which the
profile's behaviors narrow in every form; and `Nullable<T>`, which a field
that is not required writes by having no `required`. Two tests keep the
table honest (`internal/registry/registrytest/capability_profile_test.go`):
every core decorator has a property or a stated reason for none, so a
decorator added to the core without one fails; and over every TypeScript
fixture service of the frontend's tests, a property is set only when the
source writes one of the constructs listed for it, and every construct the
fixtures write is held to a property.

**Catalogs.** `superschematic catalog` prints the profile's subset
(`internal/agentcatalog/profile.go`). The decorator catalog has no entry
for a prohibited decorator, no row for a prohibited kind, and prints a
type wrapper, with the types of its arguments, only when the profile
allows it. The behavior catalog has no section and no config type for a
prohibited behavior. Each page, the scalars' and the capability map
included, then loses what still names a prohibited construct as code: the
section under such a heading, a fenced declaration with its comment, a
table row, a list item, and the sentences of a paragraph. Named as code
means `@name` for a decorator, and a code span, a quoted name or a generic
(`Name<`) for a type wrapper, a behavior or a bundle. A construct named as
a plain word of prose is not seen, and neither is a kind's name outside
the decorator catalog's table.

**JSON Schema.** Section 5 says how `superschematic json-schema` narrows
the schema it prints.

## 4. The open IR

### 4.1 Slots

The IR has two open slots, both `map[string]json.RawMessage`:

- `Extensions` on `Schema`, `TypeDef`, `FieldDef` (which also holds
  operations) and `OperationSet`. The key is an extension name. The value
  is one JSON object whose keys are that extension's decorator names.
- `Documents` on `Schema`. The key is a `DocumentSpec.Name`.

Core decorators never write `Extensions`; they write typed fields. The
values are raw JSON rather than interfaces so the persisted IR decodes back
into the same Go types.

Behaviors are the one place an extension's data sits outside its
`extensions.<name>` slot: `TypeDef.Behaviors` is a core field that holds
core and extension behaviors alike, and an extension's are told apart by
the `<extension>.` prefix of their names (section 3.16). That is why an
extension name may not contain a dot. The IR is its own module (D1), so an extension, a
runtime or a tool reads it without linking the compiler.

A field that carries acme's `@shelf({ aisle: 3, bay: "B" })` in the
TypeScript form has this next to its core keys in the IR, and the data forms
write the same object:

```json
"extensions": { "acme": { "shelf": { "aisle": 3, "bay": "B" } } }
```

A marker such as acme's `@feedKey` is `true` in the same object:
`"acme": { "feedKey": true, "shelf": { ... } }`. A class in an argument is
a class reference there (section 3.4): acme's `@crossSell({ with: Product })`
is `"acme": { "crossSell": { "with": { "class": "Product" } } }` on the type.

### 4.2 Codecs

`ir/extensions.go` is the typed access layer:

| Function | Does |
| --- | --- |
| `GetExtension[T](node, ext)` | decode `Extensions[ext]` into `T`; `ok` is false when absent |
| `SetExtension[T](node, ext, v)` | encode `v` canonically and store it; a value that encodes to `{}` deletes the key |
| `UpdateExtension[T](node, ext, fn)` | read, let `fn` modify, store; what most `Apply` functions call |
| `GetDocument[T](schema, name)`, `SetDocument[T]` | the same over `Documents`; `SetDocument` keeps `{}`, because a document's presence runs its generator |
| `CanonicalJSON(raw)` | compact JSON, object keys sorted, arrays and number literals as written |

Every path that stores extension or document data or a behavior's config
runs `CanonicalJSON`: the codecs, the data-form readers
(`CanonicalizeExtensions`, `CanonicalizeDocuments`,
`CanonicalizeBehaviors`) and the document loader. The persisted IR is the
same whether a value came from TypeScript, JSON or YAML.

An extension defines one Go struct per node type it writes (acme's
`fieldExt`) and adds a member per decorator. Adding a decorator is a new
member, a new `DecoratorSpec` and a new TypeScript export.

### 4.3 Persisted form

Both slots are `omitempty`, and `NewSchema` does not allocate them. A schema
that uses no extension decorator and carries no document marshals without
either key, so linking an extension does not change `--emit-ir` output or
generated code for schemas that do not use it. `ir/extensions_test.go`
pins the empty-map case.

A schema loaded by a binary that links an extension may carry that
extension's data. A binary without the extension rejects a data-form file
that carries it (section 5) and does not run generators for a document it
has no spec for (section 7.1).

## 5. JSON Schema composition for the data forms

The JSON and YAML readers validate each file against the schema-file JSON
Schema, which `schemafile.DefinitionFor(reg)` builds per registry:

1. Reflect the IR structs with `invopop/jsonschema`.
2. Set the `enum` of `Document.kind` to `reg.Kinds()`.
3. Close every `extensions` property (on the document root, `TypeDef`,
   `FieldDef` and `OperationSet`) to the registered extension names. On
   `TypeDef`, `FieldDef` and `OperationSet`, each extension's object is
   closed to its decorators for that node's targets, and each decorator's
   value is its `Args` schema, or `{"const": true}` when it takes no
   argument. No decorator targets the schema root, so there each
   extension's value is an open object the extension owns.
4. Close `documents` on the document to the registered document names, each
   with its `DocumentSpec.Schema`.
5. Add the registry's tool invocation policy key to `OperationMCP`, with
   its values as the enum and its default as the default (section 3.15).
6. Close `BehaviorRef`, the entries of a type's `behaviors`, to the
   registered behaviors: `name` is one of their names, and an `if`/`then`
   per behavior holds its `config` to its `configSchema`, the way a
   decorator's value is its `Args`. A behavior without a config schema
   takes the empty closed object, and a config schema that rejects `{}`
   makes `config` required (section 3.16). The core registers three, so
   every registry has some; a registry with none (a test's) gives
   `behaviors` no entry (`maxItems: 0`) and `name` no enum, since ajv
   refuses an empty one.
7. Give every property the Go encoder omits at one value that value as its
   default: an `omitempty` string, bool or number that is not a pointer
   (`""`, `false`, `0`) and an `omitempty` slice or map (`[]`, `{}`). A
   behavior's `config` is raw JSON, which the readers store as absent when
   it is `{}`, so its default is `{}`. A pointer keeps its zero value and
   has no default. A reader in another language drops a property that
   holds this default and so writes a document as the Go reader decodes it
   (`@superschematic/schema-runtime`'s strict loader does).

With only the core registered, `extensions` and `documents` admit no key
and `behaviors` admits the core's three.
The compiled definition is cached per registry, keyed by a weak pointer,
the extension list and the capability profile's name. `superschematic json-schema` prints it for the binary's
registry; `--naming` selects the naming file, since the command has no
service directory.

A registry with a capability profile (section 3.19) has two documents.
The one `superschematic json-schema` prints, and `DefinitionFor` returns,
is narrowed to the profile, so an editor refuses what the profile
prohibits as the author types it:

- `Document.kind` and `ServiceRef.kind` list the kinds the profile allows.
- A type's `behaviors` and `bundles` take the behaviors and bundles it
  allows.
- A property that only prohibited decorators and type wrappers write is
  removed from its definition, which is closed, and a value only a
  prohibited decorator writes is removed from its property's enum
  (`ServiceCallers.mode`, `MemoryStoreDeclaration.kind`). The table of
  which construct writes which property is the loader's
  (`internal/loader/schemafile/capabilities.go`), so the schema and the
  loader read one profile: what the schema removes, the loader reports.

The readers validate a file against the document that is not narrowed, the
whole grammar, and the verification pass then reports each prohibited
construct by name with the profile's. A file validated against the
narrowed document would fail with the validator's words for an unknown
key, which name neither. With no profile the two documents are one, the
bytes they were before profiles existed.

`schema.config.*` is not narrowed: its `kind` admits any string, and the
pass refuses a service of a kind the profile prohibits.

Before validation the readers check slot names and behavior entries, to
give an error that names the key or behavior and where it sits. After it
they run every extension decorator through the registry the way the
TypeScript frontend does
(`internal/loader/schemafile/slots.go`): the decorator must belong to the
extension whose slot holds it, the kind must allow it, the argument is
validated against `Args`, and `Apply` runs. A decorator's `Apply` sees the
same input from every form.

`schema.config.json` and `schema.config.yaml` are validated against a
separate schema, generated from the `@superschematic/schema-config` types
and embedded in `internal/loader/schemaconfig`. Its `kind` admits any
string (`SchemaKindName`, section 6.3), and the loader then checks the kind
against the registry with an error that lists the registered kinds. Its
`outputs` object checks the core sections and admits any other key
(`SchemaOutputsDocument`): `ParseOutputs` rejects a key no registered
generator claims and validates each section against its generator's
`OutputSchema` (section 3.6).
`superschematic json-schema --config` prints the embedded schema as is.
A service directory holds one config: `schema.config.ts`,
`schema.config.json` or `schema.config.yaml`. One that holds more than one
is refused, since no form is read in preference to another
(`schemaconfig.Locate`).

## 6. The frontend

### 6.1 Authoring packages

The TypeScript frontend resolves every decorator and type wrapper to its
declaring package, through re-exports, and accepts it only from an
authoring package. `Registry.IsAuthoringPackage` is true for:

- every entry of `authoring_packages` in the naming file (the default is
  in the naming reference);
- every specifier `[package_aliases]` maps onto a declaring package;
- every package a registered decorator lists in `Packages`.

The third rule means an extension that registers a decorator from
`@acme/schema` makes that package an authoring package without a naming-file
entry. A decorator from any other package fails with
`decorator @x does not come from ...`.

Verify applies the kind's import rules to authoring imports: an import is
rejected when the kind's `ForbiddenPackages` lists the declaring package,
or when every decorator the package declares is restricted to other kinds
(`Registry.PackageAllowsKind`). The second rule keeps an extension's
authoring package out of the core kinds without the core naming it.

### 6.2 Dispatch

For each decorator on a node the walker calls `applyDecorator`
(`internal/loader/tsreader/walker.go`):

1. Look up `(name, target)`. A missing spec, or one whose `Packages` do not
   include the identifier's declaring package, is
   `decorator @x is not valid on <target>`. Two packages can therefore
   declare decorators with the same name.
2. Check `Kinds`. A decorator outside them fails with
   `@x is only allowed in A or B schemas (this service is kind C)`.
3. Resolve the spec's class type arguments, if it takes any (section
   3.4), to class names. Evaluate the arguments statically: literals,
   object and array literals, enum members, `const` variables with an
   initializer, `service({...})` sentinel calls, `as` expressions and
   classes, local or imported, which become class references (section
   3.4). Anything computed is an error.
4. Validate against `Args`, then call `Apply`.

The walker, not the registry, decides the shape of a class: a table, an
embedded struct, a projection, an operation set or a trait. `KindSpec`
supplies the roles and whether operation sets are allowed. After the walk,
verify runs the core checks, the kind's `KindSpec.Verify` and the
registered checks for the kind (section 3.12), the same way for all three
forms.

### 6.3 Schema config kinds

In `@superschematic/schema-config`, a config's `kind` has the type
`SchemaKindName`: a member of the closed `SchemaKind` enum (the four core
kinds) or any other string (`ExtensionKind`). An extension kind is written
as a string literal:

```ts
export default defineConfig({
  name: "shop-catalog",
  kind: "Catalog",
  outputs: {
    // @ts-expect-error catalog is the acme generator's output key
    catalog: { enabled: true }
  }
});
```

The frontend reads the config statically and treats `kind` as a plain
string; `ValidateShapeWith` checks it against the registry. The static
evaluator reads through `as` expressions, so a config that casts an
extension kind (`kind: "Catalog" as SchemaKind`) also loads.

The `outputs` type in the same package lists only the core keys, so an
extension's output key needs the `@ts-expect-error` shown above; the
registry, not `tsc`, decides which keys are valid (section 7.2). The data
forms need no such escape: `schema.config.json` and `schema.config.yaml`
carry the key as it is (section 5).

A `schema.config.ts` may import other services' sentinels for its
handles, and nothing else beyond the config package (D34). `build` decides
before loading whether to write the sibling sentinels first: when the
target's kind sets `ImportsSiblingSentinels`, or when its config imports
anything but the config package. For a TypeScript config it scans the
file for `SchemaKind.<Kind>` or the quoted kind name, and for its import
specifiers, so it does not need a compiler program. `build-all`,
`build --with-deps` and `migrate` write every sentinel before discovery,
reading only each config's `name` and `kind`.

## 7. Dispatch

### 7.1 Run

`generator.Run(schema, cfg, opts)`:

1. Parse the config's `outputs` block against the registry (section 7.2).
2. Resolve `schema.Kind` in the registry; an unknown kind is an error.
   A kind whose pipeline runs the core `orm` generator (the DB kind, or
   an extension kind that lists it) needs `outputs.types.go`, since the
   Go ORM imports the Go types; without it the run fails here.
3. Take `reg.Pipeline(kind)`: the kind's `Pipeline` in order, then every
   other generator whose `Kinds` lists the kind, in registration order.
4. Call each generator's `Enabled`. Collect the `Dirs` of the enabled ones
   and fail, before any runs, if two claim the same directory, if a
   type of an API composes a behavior, if a table composes one or the
   schema uses such a table of a DB service and an enabled generator does
   not set `RendersFieldBehaviors` (section 3.16), or if `types` is
   enabled and a
   library it writes imports the types of a dependency whose config does
   not enable that language. The dependencies are the ones
   `codegen.TypeDependencies` finds in `Schema.Imports`: those that
   contribute an enum, a union or an object type rather than only
   scalars. `Options.DependencyConfig` supplies their configs;
   `build-all` and `build --with-deps` set it, and without it (a single
   `build`) the run logs the dependencies it did not check.
5. Run the enabled generators in order. `envConfig` writes the loader of
   an `@envVars` class in the language `outputs.types` picks: Go when
   `go` is on, Rust when only `rust` is. The Go loader imports the Go
   types, so with neither on it writes the class's `values-schema.json`
   alone. The TypeScript types generator writes the class's TypeScript
   loader, `config.ts`, into the types package whenever `typescript` is
   on (D22). A run with none of the three logs that it wrote no loader.
6. Run the document generators: for every registered `DocumentSpec` with a
   `Generate` whose name is present in `Schema.Documents`, in name order.
   They run whatever the kind's pipeline and the `outputs` switches say. A
   document with no registered spec is left alone.
7. Sort `Result.Skipped` and return.

The public `generator.Run` forwards to `Run`, for extension tests.

### 7.2 Outputs

`ParseOutputs(raw, reg)` accepts only keys that some generator claims as
its `OutputKey`. The error lists the core keys in registration order
(`types`, `sql`, `api`, `sdk`, `ci`, `engine`), then the extension keys sorted. It
validates each section against the `OutputSchema` of the generator that
claims its key, decodes the core sections into typed fields, checks their
target languages, fills the API defaults, rejects an enabled `outputs.api`
and an `outputs.sdk` language whose `outputs.types` language is off (each
imports that types package; `GO`, `RUST` and `TYPESCRIPT` servers need
`go`, `rust` and `typescript`), rejects an unknown key in `outputs.sql`,
and keeps every section raw in `Outputs.Raw`. It does not know the kind,
so the ORM's need for the Go types is checked by `Run` (section 7.1) and
`generator.ExpectedOutputDirs` instead. An extension
generator reads its own section with `registry.DecodeOutput(outputs, key,
&v)`, usually in `Enabled`; the section has already passed its
`OutputSchema`.

### 7.3 build-all

`build-all` writes every service's sentinel (`buildplan.EnsureSentinels`,
section 6.3), then discovers the services under the services root with the
command's registry (`buildplan.DiscoverWith`), so an extension kind in a
sibling config is known at discovery. Each service's expected output
directories come from the `Dirs` of its present documents and of the
enabled generators in its pipeline; the `--cache` layer stores and restores
those. `generator.ExpectedOutputDirs` refuses the configs `Run` refuses
before its pipeline (section 7.1, steps 1 and 2), so such a service fails
discovery and nothing is built. Services build in dependency order, each
with the discovered schema set as the document loaders' `Catalog`. The
dependency graph is written next, and its `[deps] copy` when the naming
file sets one. The hooks run last, whether or not any service was built
(section 3.8).

### 7.4 Build cache key

A service's cache key, which is also its stamp, hashes the service's
schema tree, its `authDb`'s tree, the files its documents imported from
elsewhere under the schemas root, the keys of its dependencies, the
resolved naming's keys a build of its kind reads (`Registry.NamingKeys`,
D203; all of it but `[deps]` for a kind the registry cannot bound), the
`[cache] inputs` files, the schemas
workspace's `package.json` and `bun.lock`, the `go`, `bun`, `rustc` and
`cargo` versions on the `PATH`, and the tool digest.

The tool digest stands for the generator code. By default it is a SHA-256
of the running executable, so a rebuilt binary misses every entry its
predecessor stored. That is safe, but it only shares entries between
identical binaries. `make build` and the release pipeline build with
`-trimpath -buildvcs=false`, so the binary depends on the Go sources and
the link inputs, not on the checkout path or the commit. Rebuilding the
same sources in the same checkout gives the same bytes. Two checkouts
still link different binaries: `CGO_LDFLAGS` names each checkout's own
superscalar archive by absolute path, and the Go build ID hashes the
linker flags. On macOS even an empty build ID (`-ldflags=-buildid=`)
leaves a different `LC_UUID`.

A distribution whose checkouts should share the cache sets
`cli.Config.ToolDigest` (section 3.9) to a digest of everything that
shapes its outputs: its extension sources, any templates or data they
embed, and the superschematic version it links (its `go.sum` lines, or
the commit it pins). The digest replaces the executable hash and nothing
else, so the schema, naming and toolchain parts of the key still apply.
A digest that misses a changed input hands out entries that other code
generated. Embed it at build time, from `//go:embed` of the sources or a
file `go generate` writes, rather than reading files at run time.
`examples/acme-schematic` leaves it unset: it links the core through a
`replace` to this checkout, so a digest of its own files would miss core
edits.

## 8. Auth providers

### 8.1 Interface

```go
type AuthProvider interface {
    Name() string
    Analyze(api, upstream *ir.Schema) (AuthModel, error)
    Endpoint(op *ir.FieldDef, set *ir.OperationSet, ep *EndpointInfo) error
    Templates() embed.FS
    Funcs() template.FuncMap
    Files(output *APIOutput) []codegen.ConditionalFile
    OpenAPIParameters(output *APIOutput) []map[string]any
}
```

The `api` generator takes the provider `auth_provider` selects
(`Registry.SelectedAuthProvider`) and:

- calls `Analyze` once with the API schema and the upstream DB schema its
  config's `authDb` names (nil when the API is not public, unless that
  schema declares the user model). `AuthModel.User` is the core user
  model (D50) the upstream declares: the table with the `User` trait,
  found by the trait and never by name, with its key, login and name
  fields and the `UserRole` table beside it. `AuthModel.Identity` says
  the generated server authenticates with the identity runtime over it;
  `Extra` holds the provider's own findings.
  `registry.AnalyzeSessionStores` is the core half, which sets `User` and
  `Identity` together, and `registry.HasTable` the probe for a table of
  the provider's own;
- calls `Endpoint` per operation. The core has already set `RequiresAuth`
  and the required permissions; the provider sets `IsScopedEndpoint` and
  `ScopeParamName` (the SDK generators read them) and its own `Auth` data;
- renders the core templates, which call the provider at fixed hook points
  through `authSnippet`. `apigen.AuthSnippets` lists the twenty-four snippets
  (imports, context shims, store adapters, config fields, route setup, the
  per-route permission middleware, `go.mod` lines, and the principal
  `caller.go` binds as the ORM's caller, D87). A provider defines every
  one, empty when it adds nothing. The per-route permission middleware runs
  after the route's rate and body limits and its service step (D37), and
  before its payload decryptor and timeout, so it reads the caller from the
  request context, never from the body. `routeMiddlewaresFirst` comes
  before every other middleware of a route, the webhook signature, rate
  limit and body limit among them, for a step that must refuse a request
  before any other step counts it. A route with no other middleware gets a
  list when the snippet is not empty. `routeMiddlewaresAfterDecrypt` comes
  after the payload decryptor and before the timeout, so a step there reads
  the request the handler reads. `routesConfigFields` adds `Config`
  fields to every API, public or not, for the values those middlewares
  read, and `routesDeclarations` adds the top-level declarations of
  `routes.go` they call. `routesConfigPrepare` opens `RegisterRoutes`,
  before it validates `cfg`: statements that fill a core field from the
  provider's fields, such as a store a provider's `Config` takes under
  another name. `routeUploadBody` and `routeQueryList` replace the core's reading of
  a request when they are not empty, for a provider whose clients know
  another server's answers: `routeUploadBody` reads an upload route's
  body (its data is the `EndpointInfo`) and declares `input` and `files`,
  which the implementation call reads, and `routeQueryList` reads one list
  in the query string (its data is the `Param`) and declares the list's
  variable, named by its `GoName`. A route whose upload the provider reads
  makes `routes.go` drop the `bytes`, `io` and `mime/multipart` imports
  that only the core's block uses, and a list the provider reads gets no
  `bodyargs.Arg`. A route with a service clause runs
  `AuthMiddleware` and `routesProtectedMiddleware` in its own chain, just
  before the permission middleware, instead of on the protected group. The
  generator checks the set when it
  parses the templates, before it writes a file, and
  `registry.AuthSnippetFunc(provider)` runs the same check in a provider's
  own test. With `Identity` set, the core templates wire the identity
  runtime themselves, public or not: `Config.Identity`, `AuthMiddleware`
  defaulting to the service's middleware, the user model's routes on the
  runtime's handlers, `identity.go`'s `NewIdentity` and route table, and
  the CORS middleware; the auth-middleware snippets render beside it;
- renders the provider's whole files (`Files`) next to the core files and
  adds `OpenAPIParameters` to every operation of the OpenAPI document. A
  whole file whose condition holds and whose name is a core file's, such
  as `context.go` or `middleware.go`, replaces that file: the core does
  not write it. A provider whose request context or middleware has a
  shape of its own renders the whole file so.

The snippet hooks and a replacing whole file are the only ways a provider
changes a core file.

### 8.2 The core session provider

`internal/generator/apigen/sessionauth` registers as `session`, the default
`auth_provider`. It is the core user model (D50): an upstream schema with
a `User` table makes the server authenticate with the identity runtime
(`runtime/http/go/identity`), which signs users in, resolves sessions and
roles from the tables the core owns, and serves the user model's routes.
It generates no store adapter. Permissions are plain strings. It has no
tenancy or organization scope: no endpoint is scoped and no scope
parameter is hoisted.

Its generated code depends only on the generic runtime:
`runtime/http/go/session` (the context helpers, `RequireAuth`,
`RequirePermissions`, `RequirePermissionsWith`, `Guard`),
`runtime/http/go/identity` over the user model, and the other
provider-neutral runtime packages (D6). Permissions are dotted paths; a granted permission
covers a required one when they are equal or the required one is nested
under it, and there is no root permission.
`TestSessionProviderAPIDependsOnGenericRuntimeOnly` in
`internal/generator/apigen/compile_test.go` generates a fixture API, builds
and vets it, and fails if its dependency closure lacks the generic
`session` package, reaches a runtime package D6 left out, or its source
names a deployment-specific auth identifier.

A deployment with its own identity model, tenancy or permission vocabulary
does not add it here. It registers its own provider and ships the runtime
packages that provider's snippets import, pulling them in through the
`moduleRequires` and `moduleReplaces` snippets.

### 8.3 Writing a provider

A provider is an ordinary Go type in the extension module, registered in
`Register`. It cannot import `sessionauth`, which is internal, so it
reimplements the snippets it needs; `registry.AnalyzeSessionStores` and
`registry.HasTable` cover the model probe. A provider may build on the
user model and keep `Identity`, so the core wires the identity runtime,
or authenticate callers its own way over the same users and clear it; an
API on such a provider declares no `@userSessions` or
`@userAdministration` set, and the Go server writer refuses one that
does. acme's `apikey` (`examples/acme-schematic/ext/auth`) is the worked
example of the second: it reads an `X-API-Key` header, resolves it to a
principal through a key store, puts the principal on the context with
the session runtime's helpers, and so reuses `RequireAuth` and
`RequirePermissions` unchanged. Its principal store reads the table
`AuthModel.User` names, through the trait. The key store adapter is
generated only when the upstream DB has an `ApiKey(id, secret, user)`
table, so the generated module always compiles against the ORM it is
given.

### 8.4 TypeScript and Rust server hooks

An API schema with `outputs.api.language` set to `TYPESCRIPT` gets a Hono
router package and one set to `RUST` gets an Axum router crate. Both read the
same `APIOutput`, so the provider's `Analyze` and `Endpoint` hooks and the
registered OpenAPI and tool hooks have run. Each route's requirement goes into
the generated operation table (`@publicRoute`, an authenticated caller, the
`@requirePermission` list), and the language's HTTP runtime enforces it at
request time.

An `AuthProvider` may optionally also implement `registry.TypeScriptAuthProvider`
(`TypeScriptFiles(output *APIOutput) (files []RenderedFile, exports []string, err error)`)
and/or `registry.RustAuthProvider`
(`RustFiles(output *APIOutput) (files []RenderedFile, modules []string, err error)`)
to emit provider-specific helper modules into the generated TypeScript package
(each specifier in `exports` re-exported from `index.ts`) and Rust crate (each
name in `modules` declared as `pub mod` in `lib.rs`).
The official `keyauth` extension (`extensions/keyauth`) uses these hooks to emit
`auth-provider.ts` and `src/auth_provider.rs` carrying decoded
`[extension.keyauth]` defaults and authenticator constructors backed by the
provider-neutral `keysig` runtime modules, while leaving `session`-provider
projects untouched. The official `oidc` extension (`extensions/oidc`) does the
same over the `oidc` and `perceptions` runtime modules, with
`[extension.oidc]`'s values, and its `Analyze` turns the identity runtime off
unless `users` is `"login"` or `"directory"`.

A provider whose issuer signs the project's users in may implement
`registry.ExternalUserProvider` (`ExternalUsers() bool`, #1323). While it
answers true:

- the loader adds `UserExternalIdentity` beside the `User` table, and holds
  that table to what a first sign-in can fill: a login that is a
  `Contact.Email`, and no other required field without a default;
- an API may declare `@userAdministration` and `@userSessions({ login: false })`,
  and a set with a password login or `apiKeys` fails the load;
- the provider's `Analyze` keeps `AuthModel.Identity`, and its TypeScript
  file exports `externalSignIn(env)` and its Rust one `external_sign_in()`,
  which the generated identity service authenticates with;
- the Go server refuses the API, having no such sign-in.

A provider whose issuer's directory creates those users also implements
`registry.DirectoryUserProvider` (`DirectoryUsers() bool`, #1323). While it
answers true:

- the loader adds `deactivatedAt` and `removedAt` to `UserExternalIdentity`,
  and, in a schema with a `@team` table, `directoryExternalId` and
  `directorySyncedAt` to it, `directorySyncedAt` to its members' table, and
  the `DirectorySync` table; sqlgen writes the triggers that let only a
  transaction with a `DirectorySync` row write a marked one;
- a schema with a `@tenant` table, or a `User` whose key is no UUID, fails
  the load;
- the sign-in the provider's files export has the directory's settings
  (`ExternalSignIn.directory` in TypeScript, `ExternalSignIn::directory` in
  Rust), its issuer and its SCIM secret; the identity service then creates
  no user at a sign-in;
- the generated routers mount the SCIM routes, and the API package has
  `syncDirectory`. Both write through the core's `UserDirectory`, so a
  provider brings the settings and no routes.
D15 records the core/runtime split.

## 9. What the core registers

| Surface | Core registration |
| --- | --- |
| Kinds | `DB`, `API`, `General`, `Stack`, and `Tasks` (sections 3.3 and 3.17) |
| Decorators | 55 specs over the four targets in `registry/core_decorators.go`, `core_projection.go`, `core_stack.go`, `core_display.go`, `docs_decorators.go` and `behaviors.go`, declared in `@superschematic/{schema,db,api,schema-config,stack}`. Types (19): `trait`, `source`, `envVars`, `jsonField`, `denyUnknownFields`, `strictJSON`, `versioned`, `optimistic`, `versionGraph`, `graphMember`, `index`, `projection`, `join`, `behavior`, `display`, `stack`, `server`, `database`, `environment`. Fields (14): `key`, `unique`, `searchField`, `jsonField`, `uiHidden`, `internalMetadata`, `temporalFormat`, `conflictUnit`, `virtual`, `sourceMustProject`, `docs`, `purpose`, `icon`, `column`. Operation sets (5): `rateLimit`, `bodyLimit`, `timeout`, `requireService`, `allowService`. Operations (17): `rest`, `requirePermission`, `requireOwnership`, `auth`, `encrypted`, `publicRoute`, `webhook`, `hmacVerified`, `manualRouteRegistration`, `rateLimit`, `bodyLimit`, `timeout`, `requireService`, `allowService`, `docs`, `mcp`, `icon` |
| Generators | `types`, `sql`, `orm`, `api`, `sdks`, `envConfig`, and the Stack kind's `stack` and `server` (section 3.6; `docs/stack-model.md`, sections 5.1 and 8.1). For a schema that declares a version graph, `orm` also writes the graph's shell and `types` its descriptor (D17) |
| Auth providers | `session` (section 8.2) |
| Scalar catalog | the superscalar Go package (section 3.10) |
| Tool invocation policy | `invocationPolicy`: `auto` or `ask`, `auto` by default (section 3.15) |
| Behaviors | `Workflow`, `Comments`, `Revisions`, `Dependencies`, `Links`, `Rollups`, `Search`, `Reactions`, `Constants`, `Variants`, `Branches`, `Timers`, `StateRules`, `Numbering`, `Approvals`; the work-queue package's `Lease`, `Assignment`, `Queue`, `Presence`, `Blueprint`, `Budget`, `Retries`; the commerce package's `Stock`, `Calendar`, `Holds`, `Payments` (D70); and `Seats` and `Reconcile`, which the behaviors' core alone implements, on a table (D104) (section 3.16) |
| Documents | none |
| Build-all hooks | `tasks-install`, which installs each Tasks service's task file (section 3.8) |
| Task input resolvers | `path` and `schema` (section 3.17) |
| Task sections | `github`, which the `github` CI renderer reads; a naming file's `[tasks.sections.<name>]` registers one as data (section 3.18) |
| Checks, OpenAPI hooks, tool hooks | none |
| Platforms, connectors, targets, DNS platforms, provisioners | none (`docs/stack-model.md`, section 6) |
| Runtime features | none yet: notifications, attachments and agents register theirs as they are built (section 13) |
| Commands | `build`, `build-all`, `json-schema`, `format`, `tasks` |

The core stays provider-neutral (`CONTRIBUTING.md`, "The core stays
provider-neutral"). A surface that only one deployment needs belongs in an
extension. D10 applies that rule to features that
have a generic mechanism and distribution-specific names or policy: names
go in the naming file, rules in the extension.

## 10. Worked example and acceptance

`examples/acme-schematic` is the acceptance test of this model: a separate
Go module (`example.com/acme/schematic`, with a `replace` onto this
checkout) that imports only `registry`, `loader`, `cli` and `ir` (plus the
superscalar Go package, for the rows of its scalar catalog) and adds one of
each surface:

| Surface | acme | File |
| --- | --- | --- |
| Kind | `Catalog`, pipeline `types`, `catalog` | `ext/kind.go` |
| Decorators | `@shelf` (an argument) and `@feedKey` (a marker) from `@acme/schema`, on Catalog fields; `@crossSell`, whose argument names a class, on Catalog types | `ext/decorator.go`, `ext/cross_sell.go`, `packages/schema` |
| Scalar catalog | the core scalars plus `Acme.Photo`, a file-upload scalar whose `Acme` namespace the catalog says `@acme/schema` exports; `Product.photo` in the Catalog service bounds it with `uploadMaxBytes` | `ext/scalars.go`, `packages/schema` |
| Document | `catalog.config.yaml` on Catalog services, with a generator | `ext/document.go` |
| Generator on core kinds | `acmeManifest`, appended to DB, API, General and Catalog | `ext/manifest.go` |
| Build-all hook | `acmeInventory`, every service's manifest merged into one file | `ext/inventory.go` |
| Auth provider | `apikey` | `ext/auth/` |
| Checks and an OpenAPI hook | `acmeIcons` and `acmeDocsAudience` over the core `@icon` and `@docs`; `acmeDocsKey` moves the `@docs` record to `x-acme-docs` | `ext/docs.go` |
| Check and a tool hook | `acmeToolsClassified` requires `@mcp` on every `shop-api` operation; `acmeTools` writes acme's tool keys and icon variant | `ext/mcp.go` |
| Check on a core kind | `acmeProjectionScope`: every projection view in a DB schema binds the scope setting first | `ext/projection_policy.go` |
| Command | `describe` and `fields`, through `cli.CommandProvider` | `ext/command.go`, `ext/fields.go` |
| Configuration | `[extension.acme] region` and `projection_scope_setting`; `metadata_key_prefix`, `scalar_jsdoc_tag`, `[package_aliases]` (`@acme/schema-config`) and `[deps] copy` | `ext/extension.go`, `schemas/superschematic.toml` |
| Tool invocation policy | `confirm`: `never` or `always`, `never` by default, with its `MCPToolOptions` augmentation | `ext/mcp.go`, `packages/schema/src/mcp.ts` |
| Behavior | `acme.Rating`, which a General data-form service in `ext/testdata/services/shop-ratings` composes, and its TypeScript twin `shop-ratings-ts` with `@behavior`; its `BehaviorConfigs` augmentation; its rules, the declarative vocabulary's, which the behaviors' core interprets with no crate (D103's step 5) | `ext/behavior.go`, `ext/rating.behavior.json`, `packages/schema/src/behaviors.ts` |
| Binary | `cli.New(cli.Config{Name: "acme-schematic"}, ext.Extension{})` | `cmd/acme-schematic` |
| A core mechanism in acme's terms | the `Planogram` version graph (D17): `Bay` and `Facing` members declared with the core's `@versionGraph`, `@graphMember` and `@conflictUnit` | `schemas/services/shop-db/src/planogram.schema.ts` |

The acceptance criterion: an extension adds every surface above without
editing a file outside its own module, and adding one more decorator stays
that way. Two scripts check it, and the `acme` job in
`.github/workflows/ci.yml` runs both:

- `scripts/smoke.sh` builds the core binary and the acme binary, runs the
  module's tests, runs `build-all` over the example schemas, and asserts
  each surface did its work: `describe` lists the kind, document,
  provider and checks; `catalog.json`, the document's output and a
  manifest per service exist, and the inventory hook merges them again
  when every service is restored from the cache; the `@shelf` payload,
  the `@feedKey` marker and `@crossSell`'s class reference, which `format`
  writes as YAML and as JSON and which load back to the same IR,
  `Acme.Photo`'s upload metadata with the `uploadMaxBytes` bound on
  `Product.photo`, and the scoped projection view are in the IR, and the view, its migration and
  its Arrow schema are written under acme's metadata key prefix; the
  generated API compiles against `apikey`; the committed graph copy is
  current; `fields` type-checks the label declarations; the `@docs`
  records reach the OpenAPI document under `x-acme-docs` and the tool
  documents carry acme's keys; `acme.Rating` reaches the IR of
  `shop-ratings` and of its TypeScript twin, `json-schema` and `format`
  accept it (to YAML and to TypeScript), and `build` writes its
  `ProductBehaviors` type;
  shop-db's `Planogram` graph expands in
  the IR, its descriptor and shell are written and the ORM and the API
  over it compile, and `format` writes the declarations back rather than
  the expansion. It also asserts that the
  core-only binary rejects the Catalog service, the `acme.Rating` behavior
  and the naming file that selects `apikey`,
  that it builds the DB and API services with `session` and the result
  compiles, and that it writes the core keys where acme's hooks write its
  own.
- `scripts/check_second_decorator.sh` applies
  `scripts/second_decorator.patch` (a `@perishable` decorator), reruns the
  smoke, checks the new payload reached the IR, and fails if any path
  outside `examples/acme-schematic/` changed.

Inside the core module, two extensions test the seams against the real
loader, generators and resolver:

- `internal/registry/registrytest` is an in-tree fixture extension with a
  kind, decorators on all four targets, a data-form document, a generator
  and two behaviors. `TestAcmeExtensionEndToEnd` loads a TypeScript fixture and its
  data-form twin, checks both produce the same IR with the decorator values
  in their slots, and runs the generator. Its `@pairsWith` takes a class:
  the tests in `class_ref_test.go` load one of the schema's own classes and
  one imported from another service's package from all three forms, carry
  them through the writers `format` uses, and fail a class the schema
  neither declares nor imports.
- `stack/stacktest` registers a fake target with its platforms,
  connectors, DNS platform and provisioner, through the public packages
  alone, and resolves a stack over the acme-shop services into golden
  `environment.json` files (`docs/stack-model.md`, section 6.7).

`extensions/deploy` and `extensions/platform`, a document-only extension
and a grouping kind, were retired once the stack targets replaced them
(D30, amended: the reference deploy and platform extensions are retired).
The core Stack kind sets `NoSentinel` and a `Verify` rule, and
`internal/loader/verify` registers a test-local kind whose decorator
package other kinds cannot import.

## 11. Known gaps

These are places where the code does less than the model implies. Each is
a candidate for a change with its own test.

1. Closed. `GeneratorSpec.OutputSchema` was not read, so an extension
   generator had to validate its own section. It is compiled at
   registration, and `ParseOutputs` validates each claimed section against
   it before any generator runs (section 3.6).
2. Closed. A data-form config (`schema.config.json` or `.yaml`) could not
   carry an extension output key, because the embedded config schema
   closed `outputs` to the core keys. The config schema now checks the core
   sections and admits any other key; `ParseOutputs` rejects a key no
   generator claims and validates the section against its `OutputSchema`
   (section 5). The YAML twin of the in-tree fixture extension
   (`internal/registry/registrytest/testdata/shop-yaml`) switches its
   generator on this way.
3. Closed. `Finalize` did not check that the `Kinds` of a generator,
   decorator, document or check name registered kinds, so a spec that
   listed an unregistered kind was inert for it. `Finalize` now fails
   (section 3.2).
4. Closed. An extension could not attach a `Verify` rule to a kind it did
   not register, so a policy check over core-kind schemas had no seam.
   `RegisterCheck` (section 3.12) is that seam.
5. Closed. `format` read schema files with the core registry only, so a
   file that used an extension kind, decorator, document or tool
   invocation policy key did not convert. It reads with the binary's
   registry (section 3.9).
6. Closed for decorators; schema-level slots and sidecar documents remain
   data-form only. The TypeScript writer renders node-level extension data
   (on types, fields, operation sets and operations) as the registry's
   registered decorators, importing each from its declaring package and
   emitting `ClassRef` arguments as bare class identifiers. Schema-level
   `extensions` and `documents` have no TypeScript authoring form, so
   `format --to=ts` continues to refuse them; JSON and YAML carry them.
7. The config schema is not composed per registry the way the schema-file
   schema is (section 5). `json-schema --config` admits any extension
   output key and does not carry its `OutputSchema`, so an editor that
   validates against it does not catch a misspelt extension key or a bad
   section. The build does.
8. Closed. `vendor_extension_prefix` in `superschematic.toml` (default
   `x-superschematic`) prefixes the OpenAPI vendor keys (`<prefix>-docs`,
   `<prefix>-reference`, `<prefix>-search`, `<prefix>-sort`), the SDK and
   MCP tool document keys (`<prefix>-scalar`, `<prefix>-reference`,
   `<prefix>-search`, `<prefix>-sort`), and the `values-schema.json`
   extension key (`<prefix>`). `RegisterOpenAPIHook` and
   `RegisterToolHook` (sections 3.13 and 3.14) still run after prefix
   seeding and take precedence when they rename a key; the MCP `_meta` key
   `superschematic/operation-guidance` remains overridable via `ToolHook`.
9. A data form's class reference to an imported name is taken on trust.
   The reader does not load the dependency, so it checks only that the
   schema's imports list the name, and cannot tell a class from an enum or
   a scalar of that name. The TypeScript form resolves the class through
   the compiler.

## 12. References

| Path | What it holds |
| --- | --- |
| `registry/registry.go` | `Registry`, `Use`, `Finalize`, the `Register*` methods |
| `registry/exports.go` | the generator leaf packages' names the registry re-exports |
| `generator/generator.go` | the public generator package: `Assemble`, `RegisterCore`, `Run`, `RustAPIOf`, `PydanticModelJSONSchema` |
| `registry/spec.go` | `KindSpec`, `DecoratorSpec`, `DocumentSpec`, `GeneratorSpec`, the contexts, `BuildAllHook` |
| `registry/core.go`, `core_decorators.go`, `core_projection.go`, `docs_decorators.go` | the core kinds and decorators |
| `registry/scalars.go`, `outputs.go` | the scalar catalog seam, `ParseOutputs` |
| `registry/behaviors.go`, `internal/loader/verify/behaviors.go`, `ir/behaviors.go` | behavior declarations, the loader's checks, `ir.BehaviorRef` |
| `internal/generator/core.go`, `generator.go` | the core generators, `Run` |
| `internal/generator/apigen/auth.go`, `apigen/sessionauth` | the provider interface, the snippet hooks, the core provider |
| `internal/generator/apigen/openapi_hooks.go`, `apigen/tools.go` | `OpenAPIHook`, `ToolHook` and where the `api` generator runs them |
| `loader/documents.go` | document loading |
| `internal/loader/tsreader/walker.go`, `evaluate.go` | decorator origin, dispatch, static evaluation |
| `internal/loader/schemafile/schema.go`, `slots.go` | the data-form JSON Schema composition and slot checks |
| `internal/loader/verify/` | import rules, class references and `KindSpec.Verify` |
| `ir/extensions.go` | the codecs |
| `ir/class_ref.go`, `registry/class_ref.go` | the class reference shape, `ClassRefSchema`, `DecodeClassRef` |
| `ir/mcp_invocation.go`, `internal/generator/apigen/tool_invocation.go` | the IR's invocation policy and its encoding, `ToolInvocationPolicy` |
| `cli/cli.go` | `cli.New`, `CommandProvider` |
| `loader/loader.go` | the loader package: `LoadService` and its options |
| `examples/acme-schematic/` | the worked example and its acceptance scripts |
| `ir/runtime_providers.go`, `registry/core_providers.go`, `loader/providers.go`, `internal/stack/providers.go` | the runtime interfaces' contracts, `@providers` and `RegisterRuntimeFeature`, the provider packages' manifests and slots, the stack's provider and coverage checks (section 13) |
| `runtime/http/typescript/src/providers/` | the runtime interfaces in TypeScript, `defineProvider`, `providersFrom`, credential injections (section 13) |
| `examples/runtime-providers/` | six provider packages and an app whose environments choose them (section 13) |
| [the decisions at commit e8e685a51](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md) | the decisions this design rests on (D1, D2, D3, D4, D6, D10, D11, D13, D15, D16); later decisions are GitHub issues labeled `decision` |

## 13. Runtime extension points

Everything above is build time: an extension is Go linked into the binary.
A running app also calls outside services, and five of them are runtime
interfaces the core defines (D159): a credential provider, a channel
adapter, a sandbox provider, a model provider and a file processor. A
provider is a package that implements one of them. The core never depends
on a provider. The docs site's
[runtime providers](https://parable-work.github.io/superschematic/guides/runtime-providers/)
guide walks the same surfaces with code.

### 13.1 The interfaces and their contracts

`ir.RuntimeContracts` names each interface and the operations a provider
of it must and may implement. The TypeScript types are in
`@superschematic/http-runtime/providers` (`CredentialProvider`,
`ChannelAdapter`, `SandboxProvider`, `ModelProvider`, `FileProcessor`),
whose `RUNTIME_CONTRACTS` is held to the Go list by
`runtime/http/testdata/runtime_contracts.json`. The interfaces exist in
TypeScript alone so far.

### 13.2 How a package declares its interface

A provider package declares itself in its `package.json`, under
`"superschematic": {"provider": {name, implements, operations, config,
role}}`. An API's config lists the packages it may use (`providers`, each
a directory relative to the service), and the loader reads each manifest
into `ir.Schema.Providers` and checks it against its contract
(`ir.RuntimeProvider.Check`): an interface the core defines, every
required operation and no unknown one, config keys, and a role whose
every permission names one capability, two dotted segments or more. In
TypeScript the package exports `defineProvider({...})`, and
`checkProviderPackage` holds the manifest to it in the package's test.

Not taken: a Go extension that registers each provider, which makes a
TypeScript package ship Go to be checked; and reading the TypeScript
definition at build time, which runs the package's code in the build.

### 13.3 Slots, config and secrets

`@providers({ SLOT: "interface" })` on an API's `@envVars` class makes
each named field a slot: its value in an environment names the provider,
and the provider reads its settings from the fields named after the slot
(`ir.ProviderConfigField`: slot `SMS` and key `URL` give `SMS_URL`), a
secret one a `Secret<T>` field. A stack binds them as any other field, so
`environment.json` shows the provider of each slot of each deployable
(`ir.ResolvedDeployable.Providers`), and swapping providers is a change
of env. The resolver refuses a slot bound to a parameter, one that names
a provider the API does not list or of another interface, and one whose
provider's settings have no field, the wrong secrecy or no binding
(`stack.CodeProvider`).

### 13.4 Coverage

`Registry.RegisterRuntimeFeature(RuntimeFeature{Name, Interface, Uses})`
registers a feature that needs a provider. `Uses` reads the API's schema
and the DB schemas it connects to. The stack generator records the
features each API uses (`stack.Service.Features`), and the resolver
refuses an environment that runs a deployable of such an API with no
slot of the feature's interface set (`stack.CodeNoProvider`). The core
registers none yet.

### 13.5 The provider's principal

Each provider acts as its own principal, of kind `extension`
(`ir.PrincipalExtension`), subject `extension:<name>`, holding its
manifest's role. `providersFrom` runs every call into a provider within
that principal, and `extensionAuthenticator` authenticates a provider
that calls the app with its own key as it: the slot's `<SLOT>_CALLER_KEY`,
a `Secret<string>` of the API's config, which every language's generated
server wraps the routes' authenticator in, outermost (#744). A credential provider returns
no value to its caller: `resolve` answers a sealed `Injection`, which only
the runner opens.
