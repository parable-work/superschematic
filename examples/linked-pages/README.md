# linked-pages

A small wiki. People write its pages together, put them inside one another,
link them to each other, comment on their words, and search them. The page's
body is a `RichText` field (#1348), and the pages are a `Tree` (#1360). The docs site's guide
(`docs/src/content/docs/guides/linked-pages.mdx`) walks through the code.

| Path | What it is |
|---|---|
| `schemas/services/wiki-db` | DB, on SQLite: `Page`, whose body people edit together (`Collaborative`), whose links are its references (`@references`), which has comments (`Comments`) and versions (`Revisions`), is searched (`@searchable`), and is a `Tree` in people's own order (`Ordered`) with a trash; and `PageCard`, a block of the wiki's own (`@block`) |
| `schemas/services/wiki-api` | API, served in TypeScript: every operation is one the build serves |
| `server/server.ts` | The server: the generated router over a SQLite file, the search route, the worker that keeps the search index, empties the trash and deletes old versions, and the web page's files |
| `server/people.ts` | The two people who may use it, by bearer token. A real app has a sign-in here |
| `web/src/editor.ts` | One page in an editor: the SDK's session, the binding of `@superschematic/richtext`, Tiptap, and how a link and a card are drawn |
| `web/src/wiki.ts` | The SDK with a person's token, the pages' titles, the pages inside one, the versions of one, the trash, the backlinks and the search |
| `web/src/tree.ts` | The sidebar: the tree, and how a page is moved, duplicated and deleted, by the mouse and by the keys |
| `web/src/versions.ts` | A page's versions: the list, a name, a look at one, and how one is restored |
| `web/src/trash.ts` | The deleted pages, and how one comes back |
| `web/src/refusals.ts` | A sentence for each thing the wiki refuses |
| `web/src/main.ts`, `web/index.html`, `web/style.css` | The web page around the editor |
| `test/wiki.test.ts` | End to end with no browser: two people in the web page's own editor, against the server |
| `scripts/build.sh` | Builds the packages the wiki imports, generates its code and bundles the web page's script |
| `scripts/check.sh` | `scripts/build.sh`, then the type check and the test |

## Run it

From the repository root, after `make setup`:

```sh
examples/linked-pages/scripts/check.sh
```

Then start the server, and open the wiki as Ann in one window and as Bob in
another:

```sh
cd examples/linked-pages
bun server/server.ts
# linked-pages: http://127.0.0.1:4180/?as=ann and http://127.0.0.1:4180/?as=bob
```

It keeps its data in `wiki.db`. `PORT` and `WIKI_DB` change either.

- Write a page in both windows at once. Each shows the other's cursor.
- "Link to…" writes a mention of a page where the cursor is, or links the
  words that are selected. "Page card…" puts the wiki's own block below.
- Open the page you linked to. It lists the pages that link to it.
- Select some words and press "Comment". The comment stays on them while
  others write around it.
- Name a version, write on, look at the named one, and restore it.
- Search for a word of a title or a body.
- Drag a page in the sidebar before, after or onto another. Drag it onto a
  page inside it, and read why not.
- Press Tab until the sidebar has the focus. The arrow keys walk the tree
  and open and close a page, Enter shows it, and Delete deletes it. With
  Alt, the arrow keys move the page: up, down, into the page above it, and
  out of the page it is in.
- Delete a page that has others inside, and restore it from the trash.

## What to change in an app of your own

- `server/people.ts` names a person by a token anyone can read. Put your
  sign-in in `callerOf` in `server/server.ts`.
- Every person may read and write every page. `@audience` on `Page` holds a
  page to some, and its levels tell who may comment and who may edit.
- `server/server.ts` makes the tables of a new file from `create.sql`. Plan
  migrations once there is data to keep (`superschematic migrate plan`).
- A stack writes such a server for you, with its configuration, health
  checks and shutdown.

## Until the packages are published

`scripts/link.sh` links the packages into `node_modules` from this
checkout, and the editor's libraries from the install of
`runtime/richtext/typescript`, whose lockfile pins them. The example has no
lockfile of its own. A project installs `@superschematic/http-runtime`,
`@superschematic/rules`, `@superschematic/richtext`, `loro-crdt`,
`@tiptap/core` and `@tiptap/pm`.
