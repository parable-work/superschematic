# Stacks, environments, and deployment guardrails

Read this before editing `@stack` definitions, deploying to GCP/Cloudflare/Kubernetes, or acknowledging migration hazards.

## Human-approval boundaries

- `superschematic stack dev` runs locally only.
- `stack bootstrap`, `stack secrets set`, `stack deploy`, and `stack destroy` act on cloud accounts and incur cost. Run `superschematic stack plan <environment>`, show the plan to the user, and execute cloud commands only when the user explicitly requests that environment.
- **Migration hazards:** generated CI deploys refuse hazardous migrations until the Stack service's `acknowledgments/<environment>.json` names the service, hazard ID, target model hash, and reason. Show all hazards from `superschematic migrate plan` or `superschematic migrate analyze <db> --from-ref origin/main` (`safe` | `warn` | `blocked`) to the user and write an acknowledgment only after they agree.

## Site & single-origin routing

- In `stack dev`, a site with `site.dev` serves its APIs under `/api/<service>` on the site's origin (`--build-sites` builds as a deploy does).
- In deployed environments, serve a site and its APIs on one origin (for cookie sessions) via `origins: [{ site, apis }]` in `@stack` instead of `trustedOrigins`, CORS, or `cookie.domain`.

## Target-specific conventions

- **Custom images (D144):** add OS packages or custom build steps via `images: [{ of, packages?, extend? }]` in `@stack` (`extend` points to a project Dockerfile built on the generated image) — never edit a generated Dockerfile.
- **GCP:**
  - Workers with `maxInstances` > `instances` autoscale with queue depth; do not write a custom scaler.
  - Long generated resource names (e.g. job service accounts > 30 chars) are automatically shortened with a prefix + hash and full-name label; do not rename schema classes to fit (explicitly named deployables still enforce target limits).
- **Cloudflare Workers + Postgres (Hyperdrive):**
  - A `postgres`-first DB on Cloudflare reaches external Postgres (Neon, Supabase, Cloud SQL) through a user-created Hyperdrive config named in environment `settings` (`{ of: Db, hyperdrive: "<id>" }` or `hyperdriveByAPI` for multiple APIs).
  - Keep the direct connection string in `HYPERDRIVE_ORIGIN_<DB>` for migrations and `stack queue dead|retry|drop|backfill` (verified against the Hyperdrive host/port/db). Do not create Hyperdrive configs or handle the connection string in app code.
  - Queue workers on Cloudflare must be TypeScript; each drains on a minute Cron Trigger and wakes early via a Workflow for imminent deadlines/enqueues (D151).
  - Password hashing for `@userSessions` over Postgres takes ~120 ms CPU and requires Workers Paid.
