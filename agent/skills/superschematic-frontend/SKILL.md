---
name: superschematic-frontend
description: Build a front end on a superschematic API with its generated SDK, live React hooks and generated forms instead of fetch, polling and copied types. Use when creating or changing a SchemaKind.Site service, or a React, Vite or shadcn/ui page that calls a superschematic API, when bun add or shadcn add fails inside web/, or when a page needs live data, optimistic updates, version conflicts, sign-in or permission checks.
---

# Building a front end

The API's build writes a client for the page: an SDK, a live client with React hooks, and forms and tables. Look there before writing a data layer.

## Set it up

1. Declare a service of kind `Site`, with `calls: [TheApi]`. `superschematic new service desk-web --kind Site` writes one. Use `@app` only for a front end that needs a server of its own.
2. In the API's config, set `outputs.sdk[TargetLanguage.TypeScript]` to `{ enabled: true, ui: true, lazyValidation: true }`. Leave out `ui` when no page uses generated forms.
3. In the stack, name `origins: [{ site: DeskWeb, apis: [DeskApi] }]`. The page and the API are then on one address, so there is no CORS, no proxy and no API address to configure.
4. Run `superschematic stack dev` and open the address it prints, not the dev server's own.

## Install packages from schemas/dist

The Bun workspace's root is `schemas/dist/package.json`, beside `web/<site>` and not above it. So `bun add` and `shadcn add` fail inside the site. Instead:

1. Write the dependency in the site's `package.json`. A generated package is `"workspace:*"`.
2. Run `bun install` in `schemas/dist`.
3. For shadcn, run `bunx shadcn@latest add <name> --dry-run` first and do steps 1 and 2 for what it lists. Then run it without `--dry-run`.

Do not make another workspace root, copy the SDK, or point at it with `file:`.

## Use what is generated

| To | Use | Not |
| --- | --- | --- |
| Call the API | `loadApis()` from `config.generated.ts`, then `desk.client({ credentials: "same-origin" })` | `fetch("/api/...")`, an address in an env var |
| Type a row | `import type { TicketView } from "@acme/desk-api-types/types"` | An interface of your own. The package's root entry loads the validators |
| Show rows that change | `@notifyChanges` on the table, `@subscribable` on the `GET`, then `useListTickets()` from the SDK's `/react` | Polling, refetching after a write |
| Page | `useListTicketsPages()`, or the SDK's `...Pages` and `...All` | Offsets |
| Write | `useUpdateTicket()`, with `optimistic` where the wait shows | Local state kept beside the server's |
| Not lose another person's edit | `@optimistic` on the table, `_version` on the view, `{ ifMatch: row._version }` on the write, and an answer to a 409 | The last write wins |
| Send a write once | `@idempotent`. The write hook's `retry` sends the same key | A disabled button |
| Show a form, a table, sign-in, people and roles | The `-ui` package's `./react` entry | A page of your own |
| Hide what a caller may not do | `mayTake(operation, me.permissions)` from the `-ui` package | A list of permissions in the site |

On a 409, read the row again and show the person both. Do not send the write again with the new version.

## Before you stop

```sh
superschematic audit code                       # raw calls to the API
superschematic stack dev schemas/services/<stack>   # and use the page
```

Name a front end that is not a Site with `audit code --client <dir>`.

More: [Build a React site](https://parable-work.github.io/superschematic/guides/react-sites/), and `examples/support-desk` in the checkout.
