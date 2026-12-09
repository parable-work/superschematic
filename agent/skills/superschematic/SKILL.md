---
name: superschematic
description: Build backends with superschematic by declaring them in schema files (.schema.ts), not by writing SQL, migrations, validation, DTOs, routes, auth checks, OpenAPI or clients. The compiler generates Postgres and SQLite DDL, migration plans, repositories, validated servers in Go, TypeScript or Rust, OpenAPI, SDKs in four languages, MCP tools and deploys. Use whenever a project has a superschematic.toml or schema.config.ts, or the task is to add or change a type, table, field, route, permission, row access rule, user model, job, queue, search, notification, agent run, bucket, memory store, site or environment in such a project, or to start a new one.
---

# superschematic

superschematic is a schema compiler. Declare data, operations, permissions, behaviors, and environments once in `.schema.ts` files, and let `superschematic build` generate every layer that would otherwise restate them. **Declare what the schema can express; write only the business logic and tests it cannot.**

## What you declare vs. what you write

Before writing boilerplate, check `superschematic catalog capabilities` or the topic guides in `references/` below.

**Declare in schemas (never hand-write or edit `<schemas-root>/dist/`):**
- Tables, DDL, migrations, `@query` typed SQL reports (`queries verify`), `@projection` read views, and `@seedRows`
- Scalar validation (`superschematic catalog scalars`) and `Validate<T, {...}>`
- Request/response DTOs, `@source(Table)` views, and `@tableOperation()` CRUD handlers
- Routing, argument decoding, `@paginated` / `SortBy` / `SearchQuery` / `FilterBy`, `@subscribable` live feeds, `@idempotent`, `@rateLimit`, webhook signatures
- Auth, `@userSessions` (cookies/API keys/OAuth 2.1), `@requirePermission`, `@audience`, `@tenantScoped` RLS, `@auditChain`, `@erasureRoot`
- Stateful table behaviors (`Workflow`, `Timers`, `Reactions`, `Approvals`, `Lease`, `Budget`, `Comments`, `Moderation`, etc.)
- `@job`, `@queue`, `@worker`, `@deriver`, `@searchable`, `@notifier`, `@party`, `@agents`, `@mcp` tools, `@envVars`, Dockerfiles, CI, and `@stack` deploys

**Write by hand:**
- Operation bodies that are not `@tableOperation` (implementing generated `Constructor`, `Implementations`, `Deps` in Go, TypeScript, or Rust)
- Ownership checks behind `@requireOwnership`
- `@virtual` view fields, `@job` / `@worker` / `@deriver` / `@manualRouteRegistration` bodies, and tests

## Service kinds

A **schemas root** holds `superschematic.toml`, `tsconfig.base.json`, and `services/<name>/` (`schema.config.ts` + `src/*.schema.ts`). Schema classes are `abstract`; operation bodies are `throw new Error("schema declaration only")`.

| Kind | A class declares | Authoring imports | Generates |
| --- | --- | --- | --- |
| `General` | shared type; `@envVars` service config | `@superschematic/schema`, `superscalar` | types, env loader |
| `DB` | table (`@key`), `@query`, `@projection`, `@queue` | `+ @superschematic/db` | SQL, migrations, Go/TS/Rust ORMs, types |
| `API` | DTOs, `@source(Table)` views, operation sets | `+ @superschematic/api` | types, server, OpenAPI, SDKs, MCP tools |
| `Stack` | `@stack`, servers, DBs, environments | `@superschematic/stack` | entrypoints, `environment.json`, CI, deploys |
| `MemoryStore` | expiring `@channel` / `@key` (Redis/Valkey) | `@superschematic/memory-store`, `superscalar` | typed store definitions per language |
| `Tasks` | `@task` / `@tasks` build-graph units (D203) | `@superschematic/tasks` | forge task file (`tasks --check`, `tasks plan`) |
| `Bucket`, `Site` | config-only file bucket or static front end | `@superschematic/schema-config` | bucket/site bindings and deploy config |

Wire services in `schema.config.ts` via generated **sentinels** (`src/service.generated.ts`, exported from `src/index.ts`; commit both) using `authDb`, `dependencies`, `calls`, `buckets`, `memoryStores`, and `rateLimitStore`.

## Verification loop

```sh
superschematic check --json                           # fast static check (tens of ms, writes nothing)
superschematic check --watch --json schemas/services  # continuous verification while editing
superschematic queries verify schemas/services/<db>   # whenever @query SQL or its tables change
superschematic build-all schemas/services             # generate all layers in dependency order
superschematic build --with-deps schemas/services/<svc>
superschematic stack dev schemas/services/<stack>     # run stack locally with Docker Postgres
superschematic migrate plan schemas/services/<db> --from-ref origin/main
```

1. **Edit schemas** using scalars first, then wrappers/decorators.
2. **Check before building.** Compiler diagnostics name the exact field, fix, and decision record (`(D34)`). Fix the schema rather than working around errors in app code. Inspect compiler input with `superschematic build <dir> --emit-ir | jq` when output is unexpected.
3. **Implement against generated interfaces.** `build --scaffold` (or a stack build) creates starter packages at `{go,typescript,rust}/<service>` without overwriting existing files. Construct branded scalars via `parse<Scalar>Strict` / `normalize<Scalar>Strict`, never type casts.
4. **Verify end-to-end** against generated SDKs and `stack dev`.

## Starting a project

```sh
superschematic init --template api-auth --language typescript --superschematic <checkout>
superschematic new service shop-db --kind DB
superschematic new service shop-api --kind API
superschematic stack init
```

Templates: `empty` (default), `api-db`, `api-auth`, `api-worker`, `full-stack`; `--language go|typescript|rust`. Both `init` and `new service` refuse to overwrite existing files.

## Boundaries — stop and ask the user

- **Cloud deploys & costs:** `stack bootstrap`, `stack secrets set`, `stack deploy`, and `stack destroy` modify cloud accounts and incur cost. Run `superschematic stack plan <env>` first and act only when the user approves that environment.
- **Migration hazards:** show all `destructive` or `data-dependent` hazards from `migrate plan` / `migrate analyze` to the user. Name renames explicitly (`table.old=table.new`) and add `acknowledgments/<env>.json` entries only after user agreement.
- **MCP confirmations:** never supply a `confirmationToken` the user has not explicitly confirmed.

## On-demand references

### Live compiler catalogs (always match your binary & extensions)

Run targeted lookups rather than reading entire catalogs:

| Command | Contents |
| --- | --- |
| `superschematic catalog capabilities` | need -> declaration -> generated -> hand-written |
| `superschematic catalog scalars` | all scalars, checks, SQL & language types |
| `superschematic catalog decorators` | decorators/wrappers (e.g. `\| grep -A 15 '^### \`@paginated\`'`) |
| `superschematic catalog behaviors` | behavior configs, requirements, generated fields/ops |
| `superschematic json-schema` | JSON/YAML schema-file contract |

### Topic guides in this skill (read only the area you are working on)

| File | When to read |
| --- | --- |
| `references/data-and-storage.md` | DB tables, `@query`, `@projection`, `@stateMachine`, `@fenced`, `@optimistic`, `Encrypted<T>`, `Mergeable`, `Aliased`, `@references`, `@attachments`, `@versionGraph`, SQLite/D1, module boundaries |
| `references/auth-tenancy-and-compliance.md` | `@userSessions`, API keys, OAuth 2.1, `keyauth`, `@tenantScoped` RLS, `@audience`, `@auditChain`, `@erasureRoot`, conformance tracing, `@envVars` |
| `references/api-realtime-and-mcp.md` | `@tableOperation`, `@paginated`/`FilterBy`/`SortBy`, `@subscribable` feeds & React hooks, `@idempotent`, `@rateLimit`, `@job`/`@queue`/`@worker`, `@mcp` tools, `@app`/Topcoat, JSON serialization |
| `references/behaviors.md` | Table behaviors (`Workflow`, `Timers`, `Reactions`, `Constants`, `StateRules`, `Approvals`, `Lease`, `Retries`, `Presence`, `Budget`, `Seats`, `Reconcile`, `Schedules`, `Pool`, `Rollups`, `Dependencies`, `Blueprint`, `Numbering`, `Revisions`, `Comments`, `Moderation`, `Derived`, `Provenance`, commerce, custom `@declaresBehavior`) |
| `references/orchestration-and-engines.md` | `@searchable`, `Recurrence`/`@calendarSource`, `@notifier`/push wakes, `@party`, `@agents` + IFC + runtime providers, `superschematic-dev` & runtime engine modes |
| `references/deploy-and-stacks.md` | Stack deploys, hazard acknowledgments, single-origin `origins`, GCP scaling/images, Cloudflare Workers + Hyperdrive |

Full docs: <https://parable-work.github.io/superschematic/>. If your binary predates `superschematic catalog`, consult the docs site and let the user know.
