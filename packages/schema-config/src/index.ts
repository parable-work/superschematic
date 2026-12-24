/**
 * The kinds the core compiler registers. Closed: an extension adds a kind by
 * registering it with superschematic, not by extending this enum. A Stack
 * service declares what runs where over the others (`@superschematic/stack`)
 * and is named by none, so it has no sentinel. A Site service is a static
 * site: its config names the APIs it calls and how it builds, and its code
 * sits at its implementation path (D55). A Bucket service is private object
 * storage that APIs list in their `buckets` (D54): its config is all it
 * has, `{ name, kind: SchemaKind.Bucket, outputs: {} }`, with
 * `contentAddressed: true` for one that names its objects by their
 * content (D142). A MemoryStore
 * service is a Redis or Valkey server the replicas of a stack share, which
 * holds no fact (D75): its schema declares each channel and key it carries
 * (`@superschematic/memory-store`), and APIs list it in their
 * `memoryStores`. A Tasks service declares the work a commit of its
 * repository needs, a class per task (`@superschematic/tasks`, D203): its
 * build writes the task file a forge reads, and nothing names it, so it
 * has no sentinel.
 */
export enum SchemaKind {
  DB = "DB",
  API = "API",
  General = "General",
  Stack = "Stack",
  Site = "Site",
  Bucket = "Bucket",
  MemoryStore = "MemoryStore",
  Tasks = "Tasks"
}

/**
 * The name of a kind an extension registers ("Catalog"). The authoring
 * packages cannot see the registry, so the name is any string here; superschematic
 * checks it against the registered kinds when it loads the config.
 */
// `string & {}` rather than `string`: a bare string in the SchemaKindName
// union would swallow the enum members and their completions. The generated
// JSON Schema renders it as a plain string.
export type ExtensionKind = string & {};

/** What a config's `kind` admits: a core SchemaKind member or an extension kind name. */
export type SchemaKindName = SchemaKind | ExtensionKind;

export enum TargetLanguage {
  Go = "go",
  TypeScript = "typescript",
  Python = "python",
  Rust = "rust"
}

/**
 * A handle to a service: what service() returns and a generated sentinel
 * exports. K is the service's kind, as a string ("API"), C the type of its
 * @envVars class, J the names of its @job classes, W the names of its
 * @worker classes, D the names of its @deriver classes and A the names of
 * its @app classes. All six are phantom: the sentinel generator writes
 * them (`service<"API", ShopApiConfig, "ExpireCarts", "FulfilOrders">({...})`),
 * and superschematic reads only name and kind. A DB or General handle has
 * no config type, no jobs, no workers, no derivers and no apps, nor has an
 * API without an @envVars class, a @job class, a @worker class, a @deriver
 * class or an @app class, or a handle written by hand, so C, J, W, D and A
 * keep their defaults: any config, and any job, worker, deriver or app
 * name. An API with workers and no jobs has the jobs `never`, one with
 * derivers has `never` for the jobs and the workers it lacks, and one with
 * apps `never` for the jobs, the workers and the derivers it lacks.
 */
export type ServiceHandle<
  K extends SchemaKindName = SchemaKindName,
  C = unknown,
  J extends string = string,
  W extends string = string,
  D extends string = string,
  A extends string = string
> = {
  readonly __brand: "ServiceHandle";
  readonly name: string;
  readonly kind: K;
  /** Optional import alias from [imports.<alias>] for a service owned by another repository. */
  readonly import?: string;
  /** Phantom: carries C for the type checker and is never set. */
  readonly __config?: C;
  /** Phantom: carries J for the type checker and is never set. */
  readonly __jobs?: J;
  /** Phantom: carries W for the type checker and is never set. */
  readonly __workers?: W;
  /** Phantom: carries D for the type checker and is never set. */
  readonly __derivers?: D;
  /** Phantom: carries A for the type checker and is never set. */
  readonly __apps?: A;
};

export type TargetOutputConfig = {
  readonly enabled: boolean;
};

/**
 * The type library in each language. A library imports the types of every dependency it takes types from, so each such dependency must enable the same languages; build-all and build --with-deps refuse a build where one does not. A DB schema needs go: the Go ORM the kind always generates imports the Go types.
 */
export type TypesOutputConfig = Partial<Record<TargetLanguage, TargetOutputConfig>>;

/**
 * The REST API server language. GO (the default) emits the chi server module, RUST the axum crate, TYPESCRIPT the Hono package built on the TypeScript HTTP runtime (`<out>/api/<service>`, `<scope>/<service>-api`).
 */
export type ApiLanguage = "GO" | "RUST" | "TYPESCRIPT";

/**
 * Live subscription transport and resilience settings for `@subscribable` operations (#696, #927).
 */
export type ApiSubscriptionsConfig = {
  /** Enable per-route SSE (`Accept: text/event-stream`). Defaults to true. */
  readonly sse?: boolean;
  /**
   * Optional single-socket multiplexed WebSocket endpoint path (for example `"/api/subscriptions"`).
   * Shares route authentication, `@rateLimit` (counted per `SUB` open), and RFC 9457 error codes.
   */
  readonly multiplexWebSocket?: string;
  /** Maximum concurrent subscriptions per multiplexed WebSocket connection. Defaults to 64. */
  readonly maxSubsPerConnection?: number;
  /**
   * Maximum milliseconds over which `closed("server_draining")` frames are spread uniformly
   * on `SIGTERM`/`SIGINT` so fleets do not reconnect in lockstep. Defaults to 0 unless set.
   */
  readonly drainJitterMs?: number;
  /**
   * Short-TTL singleflight cache window in milliseconds for hot connect/auth lookups
   * (such as `TeamAuthenticator` and session/grant verification). Defaults to 0 (disabled).
   */
  readonly singleflightAuthCacheMs?: number;
  /**
   * Maximum frames a stream, or a multiplexed socket, holds that its client has not read
   * before the server ends it with `closed("slow_consumer")`. At least 1. Defaults to 256.
   */
  readonly maxQueueFrames?: number;
  /**
   * Maximum bytes a stream, or a multiplexed socket, holds that its client has not read
   * before the server ends it with `closed("slow_consumer")`. At least 256. Defaults to 1048576 (1 MiB).
   */
  readonly maxQueueBytes?: number;
};

/**
 * The REST API server. The server imports the service's types in its language, so an enabled API needs that language enabled in types: go for GO (the default), rust for RUST, typescript for TYPESCRIPT.
 */
export type ApiOutputConfig = {
  readonly enabled: boolean;
  readonly language?: ApiLanguage;
  readonly scaffoldsOutputDir?: string;
  /**
   * Serve the operations the mcp decorator makes visible tools over MCP at POST /api/mcp (D81): the caller authenticates as on the API's other routes, and each tools/call runs through the route of its operation. A TypeScript, a Rust and a Go API serve it (#660). Unset is off.
   */
  readonly mcp?: boolean;
  /**
   * The Secret<string> config field the MCP endpoint signs the confirmations of its ask tools with (D93), by the envVars class that declares it and the field's name, as a stack names the secret: "McpKeys.MCP_CONFIRMATION_KEY". The API's envVars class holds the field, its own or one it extends; its value is a random string of at least 32 bytes, one per environment. Required with mcp when a visible tool's invocation policy is ask.
   */
  readonly mcpConfirmationKey?: string;
  /**
   * Domain instructions returned to MCP clients on initialize (and server/discover) when mcp is enabled. Use this to give agents a concise primer on units, sign conventions, scopes, entity relationships, privacy/audience rules, and workflows.
   */
  readonly mcpInstructions?: string;
  /**
   * Arm the router's runtime conformance seams (#928): the trace middleware, each route's operation marker and auth gate guard, and a read of SUPERSCHEMATIC_CONFORMANCE_TRACE when the router is built. With the variable unset, or with no in-memory collector installed, every seam is a no-op that allocates nothing and does no file I/O. No request can turn tracing on. superschematic conformance check replays the trace against the schema. Unset is false.
   */
  readonly conformanceTrace?: boolean;
  /**
   * Live subscription transport and resilience settings for `@subscribable` operations (#927).
   */
  readonly subscriptions?: ApiSubscriptionsConfig;
  /**
   * Write the API's standalone package at `<out>/standalone/<service>` (#1098): the entry of a self-contained ES module for Node 24 and later, bundle.ts, which bundles it into bundle.mjs and copies the WebAssembly modules it reads beside it, and the two documents a host reads without running it, openapi.json and mcp-manifest.json. The same schema gives the same bytes wherever it is built. A TYPESCRIPT API alone takes it. Unset is false.
   */
  readonly standalone?: boolean;
};

/**
 * The client SDK in each language. An SDK imports the service's types in its language, so each enabled SDK language needs the same language enabled in types.
 */
export type SdkOutputConfig = Partial<Record<Exclude<TargetLanguage, TargetLanguage.TypeScript | TargetLanguage.Rust>, TargetOutputConfig>> & {
  readonly [TargetLanguage.TypeScript]?: TypeScriptSdkOutputConfig;
  readonly [TargetLanguage.Rust]?: RustSdkOutputConfig;
};

/**
 * The Rust SDK. With mcpDispatch, the crate carries src/tool_dispatch.rs: dispatch_tool calls a tool of tools/schema.json by its name, each argument where the tool's method takes it, for an MCP server written in Rust that serves the SDK's tools through the SDK.
 */
export type RustSdkOutputConfig = TargetOutputConfig & {
  readonly mcpDispatch?: boolean;
};

/**
 * The TypeScript SDK. With lazyValidation, the SDK loads its types package's validators and parsers, and with them superscalar's WebAssembly core, on its first call rather than when it is imported (D82): a browser bundle that splits code (Vite, bun build --splitting) carries them in a chunk of its own, out of the page's first load. With ui, the build writes the API's form and record models, typed from its schema, and React's components over them, as a package beside the SDK, `<scope>/<service>-ui` at ui/typescript/<service>, which a Site that calls the API imports (#699).
 */
export type TypeScriptSdkOutputConfig = TargetOutputConfig & {
  readonly lazyValidation?: boolean;
  readonly ui?: boolean;
};

/**
 * A database the DB kind's sql output is built for.
 */
export type SqlDialect = "postgres" | "sqlite";

/**
 * The DB kind's sql output. The DDL and the ORM are implied by the kind; this block places and owns the generated projection view migrations and lists the dialects the DDL is written for.
 */
export type SqlOutputConfig = {
  /**
   * Where the projection view migrations are written, relative to the service directory. Unset keeps them under <out>/sql/<service>/projections/migrations.
   */
  readonly migrationsDir?: string;
  /**
   * The Postgres role the migrations create the views as: SET ROLE around the view DDL and RESET ROLE after it, so the schema's default privileges for that role apply. The migration runner must be a member of the role. Unset creates the views as the runner.
   */
  readonly viewOwner?: string;
  /**
   * Per-pool Postgres view owner overrides, keyed by projection pool schema name. When a projection's pool appears here, its migration switches to that role instead of viewOwner. Pools absent from the map fall back to viewOwner.
   */
  readonly viewOwners?: Readonly<Record<string, string>>;
  /**
   * The Postgres schema that holds the tables the views read: each view selects <sourceSchema>.<table> for its source table and every joined table, so it does not depend on the migration runner's search_path. Unset leaves the tables unqualified.
   */
  readonly sourceSchema?: string;
  /**
   * The databases the service is built for. With sqlite listed, the build also writes sqlite/create.sql and refuses a schema that uses what SQLite does not support, and migrate plan --dialect sqlite plans for it. The list must hold postgres: the Go ORM the kind always generates runs on Postgres. Unset is ["postgres"].
   */
  readonly dialects?: readonly SqlDialect[];
  /**
   * Where the keys of the schema's Encrypted<T> fields come from (D85). A schema with one needs it.
   */
  readonly encryption?: SqlEncryptionConfig;
  /**
   * Who the ORMs act as for a write no request's caller makes, a job's or a worker's: orm.asSystem() in TypeScript and orm.AsSystem(ctx) in Go stamp createdBy, updatedBy and deletedBy with its id (D87). The audit fields hold a user's id with no foreign key, so it needs no user row. Unset is { id: "00000000-0000-4000-8000-000000000000", name: "system" }.
   */
  readonly systemActor?: SqlSystemActorConfig;
  /**
   * An update of a table with an updatedBy field needs an acting user, as a create of a table with createdBy does: without one the ORMs refuse it (NoUserError in TypeScript, ErrNoUserInContext in Go) where they would leave a nullable updatedBy as it was (D87). Unset is false.
   */
  readonly requireUpdatedBy?: boolean;
  /**
   * The permission a write that names its own time needs, as an import of rows made in another system does (#1043, #1044): the TypeScript repository's createOne(input, { import: { createdAt, updatedAt } }), whose caller (orm.withBehaviorCaller) must hold it, and a save, a commit or a merge of one of the database's version graphs that gives its time (at) and the permissions its caller holds. A held permission covers it when they are equal or it is nested under the held one with a dot. Unset, nobody may: such a write is refused and writes nothing, never written at the clock's time instead. The acting user grants nothing, the system actor among them.
   * @minLength 1
   */
  readonly importPermission?: string;
  /**
   * The database's search index (#740): how the words of its @searchable tables are read.
   */
  readonly search?: SqlSearchConfig;
  /**
   * Arm the repositories' runtime conformance seams (#928) in the Go, TypeScript and Rust ORMs: reads of tenant-scoped and audience-guarded tables, and writes of those and of state-machine and fenced tables, record trace steps while a conformance sink is installed. Unset is false.
   */
  readonly conformanceTrace?: boolean;
  /**
   * Keep the database's behavior wake table (#1095), for one worker that drains the behavior queues of many schemas of one Postgres database: each behavior queue's table gets a trigger that lowers its queue's row to a ready message's due time in the writer's own transaction, at its commit, and the schema gets behavior_wake_settle(queue), which the worker calls once it has drained a queue. The table is the database's: it is created when it is missing and never dropped. Postgres alone. Unset writes none.
   */
  readonly behaviorWake?: SqlBehaviorWakeConfig;
  /**
   * A security_barrier view of a table that holds a reader of the database's SQL to a row rule (#1097), by the table's type: <table>_row_rule publishes the table's columns, but a secret's, and serves the rows the rule reaches for the caller the session's settings name (app.subject, app.permissions as a JSON array, app.tenant_id on a tenant-scoped table), and none while one of them is unset or empty. Postgres alone. Unset writes none unless defaultRowRulePermission is set.
   */
  readonly rowRuleViews?: Readonly<Record<string, SqlRowRuleViewConfig>>;
  /**
   * When set, generates a permission-only security_barrier row-rule view (<table>_row_rule) for every eligible DB table not listed in rowRuleViews: callers must provide app.subject and hold this permission in app.permissions. Overrides [sql].default_row_rule_permission in superschematic.toml. Postgres alone. Unset writes only explicit rowRuleViews.
   * @minLength 1
   */
  readonly defaultRowRulePermission?: string;
};

/**
 * Where the behavior wake table of a DB service's database is kept (#1095).
 */
export type SqlBehaviorWakeConfig = {
  /**
   * The coordination schema that holds the wake table, "<schema>"."behavior_wake", which every schema of the database shares: a lowercase Postgres schema name of at most 63 bytes that neither starts with pg_ nor is information_schema.
   * @pattern ^[a-z_][a-z0-9_]*$
   * @maxLength 63
   */
  readonly schema: string;
};

/**
 * The row rule a table's row-rule view holds its rows to (#1097), in the words of an operation's row rule (D108). At least one of by or overridePermission must be set.
 */
export type SqlRowRuleViewConfig = {
  /**
   * The members of the row that name who may reach it: a member that holds a subject (a UUID, text, a to-one relation's key, createdBy), a list of ids, a path through the table's relations ("unit.contract.parties.party"), or a seat of its Seats behavior ("seat:accountable"). A row is reached when any one names the caller. May be omitted when overridePermission is set to create a permission-only view.
   * @minItems 1
   */
  readonly by?: readonly string[];
  /**
   * The permission whose holder by does not hold back: they read every row. A held permission covers it when they are equal or it is nested under the held one with a dot. When by is omitted, every caller must hold this permission.
   * @minLength 1
   */
  readonly overridePermission?: string;
};

/**
 * The search index of a DB service (D155, #740).
 */
export type SqlSearchConfig = {
  /**
   * Fold diacritics, so a word finds its accented forms: on Postgres the index's words and a search's query go through the unaccent dictionary (the migrations make a text search configuration, search_unaccent, and the unaccent extension where the database lacks it), and on SQLite the FTS5 table removes diacritics. Turning it on or off migrates the index: its GIN index is built again on Postgres, and its FTS5 table on SQLite. Unset is false.
   */
  readonly foldDiacritics?: boolean;
  /**
   * Search the database's searchable tables through its environment's search index, which the stack's search database holds (@stack({ search }), #740): its worker copies each index row there after its commit, its tables' triggers enqueue every write of a row and its grants table's every write of a grant. Postgres alone. Unset is false.
   */
  readonly environment?: boolean;
  /**
   * Hold the environment's search index, environment_search_index, a copy of the index rows of the environment's databases that a stack names this database for (@stack({ search }), #740). Postgres alone. Unset is false.
   */
  readonly environmentIndex?: boolean;
};

/**
 * The system actor of a DB service's ORMs (D87).
 */
export type SqlSystemActorConfig = {
  /**
   * The actor's user id: a UUID, hyphenated.
   *
   * @pattern ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$
   */
  readonly id: string;
  /**
   * The name an app shows for the actor. Unset is "system".
   *
   * @minLength 1
   */
  readonly name?: string;
};

/**
 * The keys of a DB service's Encrypted<T> fields (D85).
 */
export type SqlEncryptionConfig = {
  /**
   * The Secret<string> field of an env vars class that holds the keys, by the type that declares the field and the field's name, as a stack names the secret: "FieldKeys.FINANCES_DB_KEY". Its value is one or more 32-byte keys in base64, separated by commas; the first encrypts, and each decrypts what it encrypted. Every API whose servers, jobs and workers open the service's ORM must hold the field in its env vars class.
   */
  readonly key: string;
};

/**
 * One CI renderer's options for a Stack service's generated workflow.
 */
export type CiRendererConfig = {
  /**
   * The branch pull requests target and a push deploys from: a branch name, not a pattern. Unset is "main".
   */
  readonly branch?: string;
  /**
   * The directory, relative to the repository root, the build installs the workflow into when it exists. Unset is the renderer's own, .github/workflows for github.
   */
  readonly install?: string;
  /**
   * Rust codegen backend for the check job's Rust compile steps: "llvm" (default, stable toolchain) or "cranelift" (opt-in pinned nightly with rustc-codegen-cranelift-preview). Release builds and Dockerfiles always remain on stable LLVM.
   */
  readonly rustCodegen?: "llvm" | "cranelift";
};

/**
 * The CI a Stack service's build writes, keyed by the renderer that writes it: github for GitHub Actions, or a renderer an extension registers. Only a Stack service sets it. The build writes each workflow under <out>/ci/<stack>/.
 */
export type CiOutputConfig = {
  readonly github?: CiRendererConfig;
  readonly [renderer: string]: CiRendererConfig | undefined;
};

/**
 * The task file a Tasks service's build writes, and the workflow of each CI its tasks run on. Only a Tasks service sets it. The build writes the files under <out>/tasks/<service>/.
 */
export type TasksOutputConfig = {
  /**
   * The path the task file is committed at, from the repository root, as ci/tasks.json. Its directory must exist. Every build-all installs the file there, and tasks --check fails when the committed file is not what the schema gives. Unset, the file is written under the output root alone.
   */
  readonly install?: string;
  /**
   * The CI the tasks run on, keyed by the renderer that writes its workflow: github for GitHub Actions, which reads the github section of the task file, or a renderer an extension registers. Each task is a job. Every build-all installs the workflow, and tasks --check holds it current as it holds the task file.
   */
  readonly ci?: TasksCiOutputConfig;
};

/**
 * The CI renderers of a Tasks service, by name.
 */
export type TasksCiOutputConfig = {
  readonly github?: TasksCiRendererConfig;
  readonly [renderer: string]: TasksCiRendererConfig | undefined;
};

/**
 * One CI renderer of a Tasks service.
 */
export type TasksCiRendererConfig = {
  /**
   * The directory the workflow is committed in, from the repository root. Its default is the renderer's own, .github/workflows for github. It must exist.
   */
  readonly install?: string;
};

export type SchemaOutputs = {
  readonly types?: TypesOutputConfig;
  readonly api?: ApiOutputConfig;
  readonly sdk?: SdkOutputConfig;
  readonly sql?: SqlOutputConfig;
  readonly server?: TargetOutputConfig;
  readonly ci?: CiOutputConfig;
  readonly tasks?: TasksOutputConfig;
};

/**
 * The outputs block of the data forms: the core keys, plus the output key of
 * any generator an extension registers. The authoring packages cannot see the
 * registry, so an extension key is any name here; superschematic checks each
 * key against the registered generators, and each section against its
 * generator's OutputSchema, when it reads the config.
 */
export type SchemaOutputsDocument = SchemaOutputs & {
  readonly [outputKey: string]: unknown;
};

/**
 * How a Site service builds and what it serves (D55). Its code is the package at the naming file's [implementation_paths] site template, web/{service} unless set, a member of the Bun workspace.
 */
export type SiteConfig = {
  /**
   * The script of the site's package.json that builds it, which a deploy runs with bun run after a frozen install of the workspace. Unset is "build".
   */
  readonly build?: string;
  /**
   * The directory the build writes, relative to the site's directory and inside it. Unset is "dist".
   */
  readonly output?: string;
  /**
   * The file, relative to output, served for a path that names no file: "index.html" for a single-page application, whose router reads the path. Unset answers such a path 404.
   */
  readonly fallback?: string;
  /**
   * The site's dev server, which stack dev runs in place of building the site once, behind a proxy that serves the site and each API it calls on one origin (D82). A deploy builds the site whether it is set or not. Unset, stack dev builds the site once.
   */
  readonly dev?: SiteDevConfig;
};

/**
 * How a site's dev server runs under stack dev (D82): Vite, Bun's own (bun ./index.html), or any server that serves the site's code and reloads it on an edit.
 */
export type SiteDevConfig = {
  /**
   * The script of the site's package.json, or a binary of its dependencies, that runs the dev server, which stack dev runs with bun run after the workspace's install. Arguments go in the script. Unset is "dev".
   */
  readonly command?: string;
  /**
   * The port the dev server listens on, on loopback, for a command that picks its own. Unset, stack dev picks a port per checkout and hands it to the command in PORT, which the script passes on: "vite --port $PORT --strictPort".
   */
  readonly port?: number;
};

/**
 * How an API service resolves the active tenant for an incoming request (#923):
 * from the Host header, from a URL path prefix, or from an identity token claim.
 */
export type TenancyResolveMode = "host" | "path-prefix" | "issuer-claim";

/**
 * Row-level multi-tenancy configuration for a DB or API service (#923).
 * A DB service may set `table` and `defaultScoped`.
 * An API service may set `resolve`, `failClosedOnUnknownHost`, and `issuerClaim`.
 */
export type TenancyConfig = {
  /** Names the DB schema's tenant table (DB service only). */
  readonly table?: string;
  /** When true, DB tables default to tenant-scoped unless marked tenantGlobal, tenant, or tenantMembers (DB service only). */
  readonly defaultScoped?: boolean;
  /** How an API service resolves the active tenant (API service only). */
  readonly resolve?: TenancyResolveMode;
  /** Whether an API service fails closed when a request arrives for an unknown host; true when unset (API service only). */
  readonly failClosedOnUnknownHost?: boolean;
  /** Token claim name identifying the tenant when resolve is "issuer-claim" (API service only). */
  readonly issuerClaim?: string;
};

export type SchemaConfig = {
  readonly name: string;
  readonly kind: SchemaKindName;
  readonly public?: boolean;
  readonly authDb?: ServiceHandle;
  readonly dependencies?: readonly ServiceHandle[];
  /**
   * The API services this API's implementation calls, or this site's code calls from the browser. Only an API or a Site service sets it, and each entry is an API service's handle. Each callee is built before its caller. An API a site calls must be exposed in each stack that deploys the site.
   */
  readonly calls?: readonly ServiceHandle<"API">[];
  /**
   * The Bucket services this API's implementation uses: each is a Bucket in its Deps, and a bucket edge from its server and jobs. Only an API service sets it, and each entry is a Bucket service's handle.
   */
  readonly buckets?: readonly ServiceHandle<"Bucket">[];
  /**
   * The MemoryStore services this API's implementation uses: each is a MemoryStore in its Deps, and a memoryStore edge from its server, jobs and workers. Only an API service sets it, and each entry is a MemoryStore service's handle.
   */
  readonly memoryStores?: readonly ServiceHandle<"MemoryStore">[];
  /**
   * The MemoryStore service this API's rate-limited routes count in, so its replicas share one budget per client; while the store is unavailable each replica counts in process. It is listed in memoryStores whether or not that list names it. Only an API service sets it.
   */
  readonly rateLimitStore?: ServiceHandle<"MemoryStore">;
  /**
   * Whether this API turns away a client too old to speak to it. With true its EnvConfig gains an optional setting, MIN_CLIENT_VERSIONS, a list such as "cli=0.5.0,desktop=2.1.0", and a request whose X-Client-Version header names a listed client at a lower version is answered 426 with the problem client_too_old. Only an API service sets it.
   */
  readonly clientVersions?: boolean;
  /**
   * Whether this Bucket service names its objects by their content. With true, an API that lists it gets a content bucket in its Deps: put reads a body whole, names the object sha256/<hex> by the SHA-256 of its bytes and writes it if absent, and has, missing, get and signedUrl read by hash. Only a Bucket service sets it.
   */
  readonly contentAddressed?: boolean;
  /**
   * The largest object a content-addressed bucket puts, in bytes: a whole number above 0, 33554432 (32 MiB) when absent. Only a Bucket service whose contentAddressed is true sets it.
   */
  readonly maxBytes?: number;
  /**
   * The runtime provider packages this API may use (D159): each its directory, relative to the service's directory and starting with "./" or "../", its npm name ("@scope/name" or "name"), which resolves from the node_modules of the service's directory or one above it (#608), or, for a Go server, its Go module path ("example.com/acme/name"), which the go command resolves from the module cache (D184). The package's package.json declares the provider under "superschematic": { "provider": ... }. The build reads each and checks it against its interface's contract, and the provider slots of the API's envVars class name one of them per environment. Only an API service sets it.
   */
  readonly providers?: readonly string[];
  /**
   * How a Site service builds and what it serves. Only a Site service sets it.
   */
  readonly site?: SiteConfig;
  /**
   * Row-level multi-tenancy configuration. Only a DB or API service sets it (#923).
   */
  readonly tenancy?: TenancyConfig;
  /**
   * The generated outputs. A Site service has none, and may leave it out.
   */
  readonly outputs?: SchemaOutputs;
};

/**
 * A service reference in the JSON/YAML config forms, in dependencies,
 * calls, buckets, memoryStores and rateLimitStore. The TypeScript form builds ServiceHandle sentinels with the
 * service() helper; the data forms carry the same name + kind pair as a
 * plain object.
 */
export type ServiceDependencyRef = {
  readonly name: string;
  readonly kind: SchemaKindName;
  /** Optional import alias from [imports.<alias>] for a service owned by another repository. */
  readonly import?: string;
};

/**
 * The schema.config.json / schema.config.yaml document shape.
 *
 * This is the SchemaConfig contract projected onto plain data: authDb is the
 * service name, and dependencies and calls are explicit arrays of
 * name + kind pairs (there is no import system in the JSON/YAML forms to
 * derive them from). superschematic validates the data
 * forms against the JSON Schema generated from this type (see the
 * gen-json-schema package script).
 */
export type SchemaConfigDocument = {
  readonly name: string;
  readonly kind: SchemaKindName;
  readonly public?: boolean;
  readonly authDb?: string;
  readonly dependencies?: readonly ServiceDependencyRef[];
  /**
   * The API services this API's implementation calls, or this site's code calls from the browser. Only an API or a Site service sets it, and each entry names an API service. Each callee is built before its caller.
   */
  readonly calls?: readonly ServiceDependencyRef[];
  /**
   * The Bucket services this API's implementation uses: each is a Bucket in its Deps, and a bucket edge from its server and jobs. Only an API service sets it, and each entry names a Bucket service.
   */
  readonly buckets?: readonly ServiceDependencyRef[];
  /**
   * The MemoryStore services this API's implementation uses: each is a MemoryStore in its Deps, and a memoryStore edge from its server, jobs and workers. Only an API service sets it, and each entry names a MemoryStore service.
   */
  readonly memoryStores?: readonly ServiceDependencyRef[];
  /**
   * The MemoryStore service this API's rate-limited routes count in, so its replicas share one budget per client; while the store is unavailable each replica counts in process. It is listed in memoryStores whether or not that list names it. Only an API service sets it.
   */
  readonly rateLimitStore?: ServiceDependencyRef;
  /**
   * Whether this API turns away a client too old to speak to it. With true its EnvConfig gains an optional setting, MIN_CLIENT_VERSIONS, a list such as "cli=0.5.0,desktop=2.1.0", and a request whose X-Client-Version header names a listed client at a lower version is answered 426 with the problem client_too_old. Only an API service sets it.
   */
  readonly clientVersions?: boolean;
  /**
   * Whether this Bucket service names its objects by their content. With true, an API that lists it gets a content bucket in its Deps: put reads a body whole, names the object sha256/<hex> by the SHA-256 of its bytes and writes it if absent, and has, missing, get and signedUrl read by hash. Only a Bucket service sets it.
   */
  readonly contentAddressed?: boolean;
  /**
   * The largest object a content-addressed bucket puts, in bytes: a whole number above 0, 33554432 (32 MiB) when absent. Only a Bucket service whose contentAddressed is true sets it.
   */
  readonly maxBytes?: number;
  /**
   * The runtime provider packages this API may use (D159): each its directory, relative to the service's directory and starting with "./" or "../", its npm name ("@scope/name" or "name"), which resolves from the node_modules of the service's directory or one above it (#608), or, for a Go server, its Go module path ("example.com/acme/name"), which the go command resolves from the module cache (D184). The package's package.json declares the provider under "superschematic": { "provider": ... }. The build reads each and checks it against its interface's contract, and the provider slots of the API's envVars class name one of them per environment. Only an API service sets it.
   */
  readonly providers?: readonly string[];
  /**
   * How a Site service builds and what it serves. Only a Site service sets it.
   */
  readonly site?: SiteConfig;
  /**
   * Row-level multi-tenancy configuration. Only a DB or API service sets it (#923).
   */
  readonly tenancy?: TenancyConfig;
  /**
   * The generated outputs. A Site service has none, and may leave it out.
   */
  readonly outputs?: SchemaOutputsDocument;
};

export function defineConfig<TConfig extends SchemaConfig>(cfg: TConfig): TConfig {
  return cfg;
}

/**
 * Builds a handle to the service named. The kind comes back as its string,
 * so `service({ name: "shop-api", kind: SchemaKind.API })` is a
 * `ServiceHandle<"API">`, the type the sentinel's `service<"API">` gives.
 */
export function service<
  K extends SchemaKindName,
  C = unknown,
  J extends string = string,
  W extends string = string,
  D extends string = string,
  A extends string = string
>(cfg: { readonly name: string; readonly kind: K; readonly import?: string }): ServiceHandle<`${K}`, C, J, W, D, A> {
  return {
    __brand: "ServiceHandle",
    name: cfg.name,
    kind: cfg.kind as `${K}`,
    ...(cfg.import !== undefined ? { import: cfg.import } : {})
  };
}

/**
 * On a class of a General or API schema: its fields are the service's
 * environment variables, with a generated loader and values-schema.json. On
 * an API it is the config of the API's server, whose fields a stack's `env`
 * binds.
 */
export const envVars: ClassDecorator = () => {};

/**
 * The runtime interfaces a provider slot takes (D159, #930): a credential
 * provider, a channel adapter, a sandbox provider, a model provider, a
 * file processor, a search provider, or a one-way remote agent launcher.
 * Their TypeScript types are in `@superschematic/http-runtime/providers`.
 */
export type RuntimeInterface = "credentials" | "channel" | "sandbox" | "model" | "files" | "search" | "remote-launcher";

/**
 * On an API's @envVars class: its provider slots (D159). Each key is a
 * string field of the class whose value, in each environment, names the
 * runtime provider that serves it, one of the packages the API's config
 * lists in `providers` that implements the slot's interface. The provider
 * reads its own settings from the fields named after the slot, SMS_URL and
 * SMS_TOKEN for the setting keys URL and TOKEN of slot SMS, which the
 * class declares, a secret one as Secret<string>. A stack binds them per
 * environment, so swapping one provider for another is a config change.
 *
 * ```ts
 * @envVars
 * @providers({ SMS: "channel", VAULT: "credentials" })
 * export abstract class NotesApiConfig {
 *   SMS: Nullable<string>;
 *   SMS_URL: Nullable<string>;
 *   SMS_TOKEN: Nullable<Secret<string>>;
 *   VAULT: Nullable<string>;
 * }
 * ```
 */
export function providers(_slots: Readonly<Record<string, RuntimeInterface>>): ClassDecorator {
  return () => {};
}
