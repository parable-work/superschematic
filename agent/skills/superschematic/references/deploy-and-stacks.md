# Stacks, environments, and deployment guardrails

Read this before editing `@stack` definitions, running `stack dev`, deploying to GCP/Cloudflare/Kubernetes/workerd, or acknowledging migration hazards.

## Human-approval boundaries

- `superschematic stack dev` runs locally only.
- `stack bootstrap`, `stack secrets set`, `stack deploy`, and `stack destroy` act on cloud accounts and incur cost. Run `superschematic stack plan <environment>`, show the plan to the user, and execute cloud commands only when the user explicitly requests that environment.
- `superschematic check` resolves every environment of a Stack service, as a plan would, and reports one that does not resolve (no provider, a refused policy) at the `@stack` file without touching any account (#1149). Fix those before `stack plan`.
- **Migration hazards:** generated CI deploys refuse hazardous migrations until the Stack service's `acknowledgments/<environment>.json` names the service, hazard ID, target model hash, and reason. Show all hazards from `superschematic migrate plan` or `superschematic migrate analyze <db> --from-ref origin/main` (`safe` | `warn` | `blocked`) to the user and write an acknowledgment only after they agree.

## Running locally (`stack dev`)

- Runs the stack's local environment with Docker Postgres and migrations applied, and serves a console (tables with masked secret/encrypted fields, queues with retry and drop, jobs with run, output and traces) on 127.0.0.1 at the port it prints; `--console-port N` moves it, `--console-port 0` turns it off.
- `--watch` applies each edit to the running environment (#1256): it checks, generates, builds, migrates and restarts only the processes that changed, then prints one line, `<time> changed: <files>; <what it did>`. Wait for that line before testing an edit. `not applied` means every process runs on as it was: fix the error printed above it. When the line says that a migration began and did not finish, the database holds part of the edit, and undoing the edit does not take that back: put right in the database what stopped it and save that edit again exactly as it was. Until then no other edit to that schema applies, the same one with its raw SQL corrected included; `--remove-data` starts over. `held` means the edit's migration deletes data, or that rows of a table it names may refuse it: change or undo the edit, or ask the user before restarting `stack dev`, which applies it, or does not start when a row refuses it. A new required field with no default always fails on a table with rows: make it optional, or give it a default. It is refused for a binary or workerd environment and with `--runtime workerd`.
- `-e/--environment <env>` picks the environment. It also runs an `embedded` environment as its one binary, or a `workerd` environment under a local `workerd serve` (needs Bun and `workerd`), each with its data in the environment's state directory.
- `--runtime workerd` (or `SUPERSCHEMATIC_LOCAL_RUNTIME`, or the local environment's `local: { runtime: "workerd" }`) runs the TypeScript servers, jobs and workers in one local `workerd` process instead of Bun, SQLite databases as D1 and buckets as R2 (`guides/stacks/#typescript-on-workerd`, #1100).
- A bucket setting `{ of: Bucket, platform: "local.directory" }` keeps its objects on disk under the state directory (#1088); `--runtime workerd` refuses it.

## Site & single-origin routing

- In `stack dev`, a site with `site.dev` serves its APIs under `/api/<service>` on the site's origin (`--build-sites` builds as a deploy does).
- In deployed environments, serve a site and its APIs on one origin (for cookie sessions) via `origins: [{ site, apis }]` in `@stack` instead of `trustedOrigins`, CORS, or `cookie.domain`.

## Callers from outside the stack

- To let a service of another stack or cloud project call an `@requireService` or `@allowService` operation, add `externalCallers: [{ name, issuer, subject, serves?, to?, audience? }]` to the server's element in the environment's `settings` (for a Google service account, `issuer: "https://accounts.google.com"` and its email as `subject`). Never set `<API>_CALLERS` in `env`; the build writes it.

## Calls to another stack's API

- To call an API another stack deploys, name it in the environment's `uses: { <alias>: { services, stack, environment, audience? } }` (or `url` in place of `stack` and `environment`). Set `audience` to the one that server accepts (on gcp `//run.googleapis.com/projects/<project>/locations/<region>/services/<service>`), and the generated client sends the service credential; do not write token code.
- The other stack must admit each calling workload in its `externalCallers`, by the workload's service account email: on gcp `<workload>@<project>.iam.gserviceaccount.com`; on gke `<stack>-<workload>@<project>.iam.gserviceaccount.com`, or the workload's `existingGsaEmail`. On gke a part before the `@` of more than 24 characters is shortened and ends in a hash: read it from the `accountId` of `<workload>.gsa` in the calling stack's `environment.json`, never compose it. A server and its jobs and workers have one each, unless they share an `existingGsaEmail`.
- On gke, a workload that sets `egressRules` must also admit DNS, the other stack's API and the metadata server (`169.254.169.252/32` on port 988; on Dataplane V2 `169.254.169.254/32` on port 80).
- With no `audience` the calls carry no service credential. Only gcp and gke make one: any other target, `kubernetes` among them, refuses `audience`, so leave it out of a local environment.

## Target-specific conventions

- **Custom images (D144):** add OS packages or custom build steps via `images: [{ of, packages?, extend? }]` in `@stack` (`extend` points to a project Dockerfile built on the generated image) — never edit a generated Dockerfile.
- **GCP:**
  - Workers with `maxInstances` > `instances` autoscale with queue depth; do not write a custom scaler.
  - Long generated resource names (e.g. job service accounts > 30 chars) are automatically shortened with a prefix + hash and full-name label; do not rename schema classes to fit (explicitly named deployables still enforce target limits).
- **Kubernetes:** a `@job` runs as a `kubernetes.cronjob` (one with no schedule is a suspended CronJob), a `@worker` or `@behaviorWorker` as `kubernetes.worker`, and a `@deriver` as `kubernetes.deriver` (#1069); drain-mode workers are refused there.
- **Self-hosted workerd (`guides/stacks/#self-host-on-workerd`, #1101):** `@environment({ target: "workerd", workerd: { mode: "single" | "cluster", isolateMode?, port?, cluster?, telemetry?, kubernetes? } })` runs a TypeScript stack (servers, D1 or direct-TCP Postgres, R2, memory stores, jobs, workers, one site) on `workerd` without a Cloudflare account. `mode: "cluster"` needs `experimentalCluster: true` and an `s3://` or `gs://` `cluster.bucket`. Derivers, apps, Cloudflare KV/Queues and untrusted agent sandboxes are refused. `tailscale.host` servers may set `runtime: "workerd"`. The bundle holds only what runs on the target: a server, job, worker or site placed on `tailscale.host` or another provider is not in it, `stack dev` does not run it, and an environment with everything elsewhere has no bundle. A request from outside reaches only the servers in `expose`, under `stack dev` too, and one with a `routePrefix` setting only under that path (`guides/stacks/#which-server-answers-on-workerd`). A call between its servers, jobs and workers stays in the process, which signs it with a key it makes in memory, so `@requireService` works with nothing to set; a caller on `tailscale.host` or another provider whose key a deploy creates gets a 401 (`guides/stacks/#calls-between-servers-on-workerd`). `stack plan` and `stack deploy` refuse a server, job or worker on it (the target keeps no bundles): run `bun bundle.ts ./dist` in `<output-root>/workerd/<stack>/<env>/` and build its `Dockerfile` yourself. D1 migrates through the bundle's admin hook with the Bearer token its process holds in `WORKERD_SECRET_WORKERD_MIGRATE_TOKEN` (composed) or `WORKERD_MIGRATE_TOKEN` (multi-isolate); `stack dev` does it for you. Each `Secret<T>` is read from `WORKERD_SECRET_<NAME>`, and a Postgres database's connection string from `WORKERD_SECRET_DATABASE_<SERVICE>_URL`: `stack dev` neither starts nor migrates that database, and stops when the variable is unset. With `kubernetes`, the whole environment is one Deployment, `<stack>-<env>-workerd`, and in single mode one replica on a PersistentVolumeClaim (`storage`, `storageClass`).
- **Migration runner in a shared database:** `superschematic-migrate apply|status|adopt|record --schema <name>` works in one Postgres schema under its own lock (refusing a schema that does not exist), `--extension-schema <name>` adds schemas holding extensions to its search_path, and `--widen-only` refuses any plan with a contract step or a hazard other than blocking (#1102, #1108).
- **Cloudflare Workers + Postgres (Hyperdrive):**
  - A `postgres`-first DB on Cloudflare reaches external Postgres (Neon, Supabase, Cloud SQL) through a user-created Hyperdrive config named in environment `settings` (`{ of: Db, hyperdrive: "<id>" }` or `hyperdriveByAPI` for multiple APIs).
  - Keep the direct connection string in `HYPERDRIVE_ORIGIN_<DB>` for migrations and `stack queue dead|retry|drop|backfill` (verified against the Hyperdrive host/port/db). Do not create Hyperdrive configs or handle the connection string in app code.
  - Queue workers on Cloudflare must be TypeScript; each drains on a minute Cron Trigger and wakes early via a Workflow for imminent deadlines/enqueues (D151).
  - Password hashing for `@userSessions` over Postgres takes ~120 ms CPU and requires Workers Paid.
