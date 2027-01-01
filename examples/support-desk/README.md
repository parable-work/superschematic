# support-desk

A support team's desk: customers, their tickets and the comments on them,
with a React site, a TypeScript API and an MCP server for agents. It is the
example to copy from. Each part is done the way superschematic means it to
be done, and what the compiler can write is left to the compiler.

| | |
| --- | --- |
| `schemas/services/desk-db` | The tables, the seeded roles and one declared query |
| `schemas/services/desk-api` | The routes, sign-in, the report and the import job |
| `schemas/services/desk-web`, `desk-stack` | The site, and where it all runs |
| `typescript/desk-api` | What no declaration says: three short files, and the tests |
| `web/desk-web` | The site, on Vite, React and Tailwind |

## Run it

You need Bun, Docker, and `bin/superschematic` and
`bin/superschematic-migrate` from `make cli` at the root of the checkout,
with `bin` on your `PATH`. Build the runtime packages once, then give the
stack its one secret, any 32 characters or more, in a file git ignores:

```sh
scripts/build.sh
mkdir -p schemas/.superschematic/local/desk-stack/Dev
echo "DeskApiConfig.MCP_CONFIRMATION_KEY=$(openssl rand -hex 32)" \
  > schemas/.superschematic/local/desk-stack/Dev/secrets.env
superschematic stack dev --watch schemas/services/desk-stack
```

Open the site's address, which `stack dev` prints. The first person to make
an account is the administrator; anyone after waits until an administrator
approves them under People. An edit to the site shows at once, by Vite's
hot reload, and `--watch` applies one to a schema or to the API: it migrates
the database, and restarts what the edit changed.

To fill the desk, serve the old helpdesk's export and run the import:

```sh
bun scripts/old-helpdesk.ts
superschematic stack run Dev desk-api-import-helpdesk --stack schemas/services/desk-stack
```

`scripts/check.sh` builds everything and runs the tests, against a Postgres
that `SUPPORT_DESK_TEST_DATABASE_URL` names. For cloud targets, see
[`examples/deploy-smoke`](../deploy-smoke).

## Where to look

| To do this | Look at | Not this |
| --- | --- | --- |
| Call the API from a page | `web/desk-web/src/main.tsx`: `loadApis()` and the generated SDK, by `workspace:*` | A `fetch` wrapper, an address in an env var, copied types |
| Serve the API to the site | `origins` in `desk-stack` | A proxy, CORS, a trusted origin |
| Read, write or delete a row | `@tableOperation()` in `tickets.schema.ts` | A handler |
| Page, sort, filter, search | `listTickets`'s arguments; `screens/customers.tsx` for pages, the SDK's `...All` for every row | Offsets, a query string built by hand |
| Keep two edits from colliding | `@optimistic` on `Ticket`, `TicketForm` in `screens/ticket.tsx` | The last write wins |
| Show what others change | `@notifyChanges`, `@subscribable`, `useListTicketsPages` | Polling |
| Move a row through its states | `Workflow` and `@behaviorOperations(Ticket)` | A `status` column that a handler sets |
| Join tables for a report | `@query` in `reports.schema.ts` | `deps.db.query()` |
| Do two writes, or neither | `typescript/desk-api/tickets.ts` | Two requests from the page |
| Bring rows in from elsewhere | `typescript/desk-api/import-helpdesk.ts` | A script with a connection string |
| Manage people and roles | `screens/admin.tsx`: the generated pages | A page of your own |
| Hide what a caller may not do | `mayTake` in `app.tsx` | A list of permissions in the site |

After a change to the report's SQL, or to a table it reads, verify it again
and commit `queries.lock`:

```sh
superschematic queries verify schemas/services/desk-db --database-url postgres://...
```

## The MCP server

`POST /api/mcp` serves fourteen tools. An agent signs in with OAuth, or with
a key a person makes on their account page, and sees only the tools that
person may use. A read runs, and so does `add_comment`, which only adds.
Every other write asks: the server answers with a token, and runs the call
once the person has confirmed it.

Each tool takes up room in an agent's context on every turn, so choose them:

- Set the policy on the class, `@mcp({ reads: "auto", writes: "ask" })`, and
  a new operation has the right one from the start.
- Hide what no agent's task needs, and say why, as `deleteCustomer` does.
- Give a hand-written operation `@docs` and `@mcp`. A table operation takes
  its description from the comment above it.
- `test/mcp.test.ts` holds the whole list, so a tool is never added unseen.
  `check` warns above 25.

### Choose a behaviour for what it does, not in case

A behaviour on a table that has `@behaviorOperations` brings all its
operations, and each is a tool. On `Ticket`, beside the fourteen:

| You need | Use | Adds |
| --- | --- | --- |
| No one's edit lost | `@optimistic`: a version number per row. The desk uses it | No tool |
| That, and every old version kept to read | `@versioned`: a history table | No tool |
| People to read old versions, or to propose a change that another approves | `Revisions` | 7 tools |
| Threads, reactions, mentions, unread marks | `Comments` | 18 tools, which passes 25 |
| A list of remarks | A table, as `TicketComment` is | One per operation you declare |

If you do take one, `@behaviorOperations(Ticket, { mcp: { behaviors: ... } })`
hides the operations no agent needs.

## Signing in

The desk uses the built-in accounts: a password, held by the generated user
model. Two files know it, `schemas/services/desk-api/src/account.schema.ts`
and `web/desk-web/src/screens/sign-in.tsx`. The rest of the site only asks
`GET auth/me` who the caller is, so another way to sign in changes those two.
[`examples/workspace-sign-in`](../workspace-sign-in) signs people in with
Google in their place.

## Add a component or a package to the site

Add it in the site, then install from `schemas/dist`, the Bun workspace's
root, and commit `schemas/dist/bun.lock`:

```sh
cd web/desk-web
bunx shadcn@latest add popover     # or: bun add --exact some-package
cd ../../schemas/dist && bun install
```

The components in `src/components/ui` follow shadcn/ui, and `components.json`
tells its CLI where they go. The CLI writes a range for each package it
adds; the desk pins exact versions, so write the one it took in
`web/desk-web/package.json` before the install.

The root is beside `web/desk-web` and not above it, so the site's
`package.json` lists the generated packages as its `workspaces`, where Bun
finds them, and `bunfig.toml` keeps it from writing a lockfile there.
