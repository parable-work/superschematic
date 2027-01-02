---
title: Build a React site
description: Put a Vite, React and shadcn/ui front end on a generated SDK, as a Site service or in a directory you already have.
sidebar:
  order: 5.61
---

A front end calls its API through the generated SDK, and never with
`fetch`. This page takes a Vite and React app from nothing to live,
versioned forms. `examples/support-desk` is the finished article: a site,
its API and its stack.

## Choose where it runs

| | `SchemaKind.Site` | `@app` | A directory of your own |
| --- | --- | --- | --- |
| What it is | Files a build writes | A program that answers HTTP | Code the stack does not know |
| Use it for | A single-page app, an admin console, a static site | Pages rendered on a server, a framework with a server of its own | A front end another tool hosts |
| `stack dev` | Runs its dev server, behind one origin with its APIs | Runs the program | Nothing |
| A deploy | Publishes the files | Runs a container | Yours |

Take a Site unless the page needs a server.
[What a deploy to each cloud has been run for](/superschematic/guides/static-sites/#what-is-built)
is on the static sites page.

## Declare the site

```ts
// schemas/services/desk-web/schema.config.ts
import { DeskApi } from "@acme/desk-api";
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

export default defineConfig({
  name: "desk-web",
  kind: SchemaKind.Site,
  calls: [DeskApi],
  site: { build: "build", output: "dist", fallback: "index.html", dev: { command: "dev" } },
});
```

In the API's config, turn on what a page wants of its SDK:

```ts
outputs: {
  sdk: { [TargetLanguage.TypeScript]: { enabled: true, ui: true, lazyValidation: true } },
}
```

- **`lazyValidation`** keeps the validators and their WebAssembly, about
  1 MB gzipped, out of the first load
  ([the numbers](/superschematic/guides/static-sites/#load-superscalar-on-the-first-call)).
- **`ui`** writes forms and tables from the schema
  ([Forms and records](/superschematic/guides/static-sites/#forms-and-records)).
  A page that imports its models loads the validators with them.

In the stack, put both on one address, so the session is a cookie and
there is no CORS to configure:

```ts
@stack({ deploy: [DeskApi, DeskWeb], origins: [{ site: DeskWeb, apis: [DeskApi] }] })
export abstract class Desk {}
```

## Use Vite

The site's code is a package at `web/desk-web`. The first build writes a
small one; replace its `package.json` with this, and keep
`config.generated.ts`, which every build writes, the scaffold's
`bunfig.toml`, and its `overrides` if it wrote any:

```json
{
  "name": "@acme/desk-web-site",
  "private": true,
  "type": "module",
  "packageManager": "bun@1.4.2",
  "workspaces": [
    "../../schemas/dist/types/typescript/*",
    "../../schemas/dist/sdk/typescript/*",
    "../../schemas/dist/ui/typescript/*"
  ],
  "scripts": {
    "build": "tsc --noEmit && vite build",
    "dev": "vite --port ${PORT:-5173} --strictPort"
  },
  "dependencies": {
    "@acme/desk-api-sdk": "workspace:*",
    "@acme/desk-api-types": "workspace:*",
    "@acme/desk-api-ui": "workspace:*",
    "react": "19.3.1",
    "react-dom": "19.3.1"
  }
}
```

The dev server must listen on `PORT`, which `stack dev` picks. Leave
`server.proxy` out of `vite.config.ts`: `stack dev` already serves Vite
and the API on one address, the one it prints.

## Add a package or a component

Run `bun add`, or the shadcn CLI, in the site. Then install from the
Bun workspace's root, `schemas/dist`, and commit its lockfile:

```sh
cd web/desk-web && bunx shadcn@latest add popover
cd ../../schemas/dist && bun install
git add bun.lock
```

The root is beside `web/desk-web` and not above it, where Bun would look
for it. `workspaces` in the site's `package.json` is what lets Bun find the
SDK there, and the scaffold's `bunfig.toml` keeps it from writing a second
lockfile. [Static sites](/superschematic/guides/static-sites/#add-a-dependency-or-a-shadcn-component)
says what each line is for, and what to add to a site without them.

## Use a directory you already have

To make an existing app a Site, name the service after its directory, or
point the naming file's `[implementation_paths] site` at where it is:

```toml
[implementation_paths]
site = "apps/{service}"
```

To keep it out of the stack, make it a member of the workspace instead,
so that `workspace:*` still links the SDK as each build writes it:

```toml
[implementation_paths]
typescript_packages = ["apps/console"]
```

The build scaffolds nothing there, so give it the `packageManager`,
`workspaces` and `bunfig.toml` above yourself.

Then build the client with the API's address yourself:
`new DeskApiSDK({ baseUrl, credentials: "include" })`. The API must
allow the page's origin
([trusted origins](/superschematic/guides/users-and-sessions/)).

## Call the API

```tsx
import { DeskApiLive } from "@acme/desk-api-sdk/live";
import { DeskApiLiveProvider } from "@acme/desk-api-sdk/react";
import { loadApis } from "../config.generated.ts";

// Where the API is comes from the site's own origin, so one build runs everywhere.
const { deskApi } = await loadApis();
const sdk = deskApi.client({ credentials: "same-origin" });

createRoot(document.getElementById("root")!).render(
  <DeskApiLiveProvider client={new DeskApiLive(sdk)}>
    <App />
  </DeskApiLiveProvider>
);
```

Import types from the types package's `/types` entry, which loads no
validator.

## Read rows that stay current

A `GET` with `@subscribable`, over a table with `@notifyChanges`, gets a
hook that streams it. It needs no cache of yours, no polling and no
invalidation:

```tsx
import { useListTicketsPages } from "@acme/desk-api-sdk/react";

function Tickets() {
  const { state, loadMore } = useListTicketsPages({ limit: 50 });
  if (state.status === "loading") return <p>Loading</p>;
  if (state.status === "error") return <p>{state.error.message}</p>;
  return (
    <>
      <ul>{state.data.map(ticket => <li key={ticket.id}>{ticket.subject}</li>)}</ul>
      {state.hasMore && <button onClick={loadMore}>More</button>}
    </>
  );
}
```

Every write has a hook too, `useUpdateTicket()`, with `send`, `retry` and
an `optimistic` change
([The live client](/superschematic/guides/subscriptions/#the-typescript-live-client-and-react-hooks)).

## Save without losing an edit

Put `@optimistic` on the table and `_version` on its view. Send the
version the person began from, and only the fields they changed:

```tsx
const update = useUpdateTicket();

const sent = await update.send(ticket.id, changes, { ifMatch: ticket._version });
if (sent.status === "error" && sent.error instanceof ApiError && sent.error.statusCode === 409) {
  // Someone else saved first, and nothing was written. Read the row again,
  // show both, and let the person choose.
}
```

The TypeScript server's table operations refuse a stale version. The Go
and Rust servers do not yet, so a hand-written operation there compares
it itself.

## Check it

```sh
superschematic audit code
```

It reports a `fetch` to `/api/...` that the SDK has a method for. Name a
front end the stack does not know with `--client apps/console/src`.
