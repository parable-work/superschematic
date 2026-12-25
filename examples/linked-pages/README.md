# linked-pages

A small wiki. People write its pages together, put them inside one another,
link them to each other, comment on their words, and search them. The writer of
a page shares it with people, with a guest, with whoever has a link, or with
everyone. The page's body is a `RichText` field (#1348), and the pages are a
`Tree` (#1360). Two guides of the docs site walk through the code:
`docs/src/content/docs/guides/linked-pages.mdx`, and `sharing.mdx` beside it.

| Path | What it is |
|---|---|
| `schemas/services/wiki-db` | DB, on SQLite: `Page`, whose body people edit together (`Collaborative`), whose links are its references (`@references`), which has comments (`Comments`) and versions (`Revisions`), is searched (`@searchable`), and is a `Tree` in people's own order (`Ordered`) with a trash; whom a page is for (`@audience`) and the people it mentions (`@mentions`); and `PageCard`, a block of the wiki's own (`@block`). `people.schema.ts` has the people, the links that open pages (`@shareLinks`) and the notifier's tables |
| `schemas/services/wiki-api` | API, served in TypeScript: the build serves every operation but `openedLink` |
| `server/server.ts` | The server: the generated router over a SQLite file, the search route, the inbox, share links around the sign-in, the worker that keeps the search index, empties the trash, deletes old versions and tells people of a mention, and the web page's files |
| `server/people.ts` | The three people who may use it, by bearer token. Cara is a guest. A real app has a sign-in here |
| `web/src/editor.ts` | One page in an editor: the SDK's session, the binding of `@superschematic/richtext`, Tiptap, and how a link and a card are drawn |
| `web/src/wiki.ts` | The SDK with a person's token, the pages' titles, the pages inside one, the versions of one, the trash, the backlinks and the search |
| `web/src/tree.ts` | The sidebar: the tree, and how a page is moved, duplicated and deleted, by the mouse and by the keys |
| `web/src/versions.ts` | A page's versions: the list, a name, a look at one, and how one is restored |
| `web/src/share.ts` | The Share panel: whom a page is for, what each person may do, its links, and the people it mentions who cannot read it |
| `web/src/visit.ts` | A page for whoever is not signed in: one a link opens, or a public one |
| `web/src/trash.ts` | The deleted pages, and how one comes back |
| `web/src/refusals.ts` | A sentence for each thing the wiki refuses |
| `web/src/main.ts`, `web/index.html`, `web/style.css` | The web page around the editor |
| `test/wiki.test.ts` | End to end with no browser: its people in the web page's own editor and panels, against the server |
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
# linked-pages: http://127.0.0.1:4180/?as=ann, http://127.0.0.1:4180/?as=bob, http://127.0.0.1:4180/?as=cara
```

It keeps its data in `wiki.db`. `PORT` and `WIKI_DB` change either.

- Make a page as Ann. Bob does not see it. Press "Share", and let Bob edit it.
- Write the page in both windows at once. Each shows the other's cursor.
- "Link to…" writes a mention of a page where the cursor is, or links the
  words that are selected. "Page card…" puts the wiki's own block below.
- Open the page you linked to. It lists the pages that link to it.
- Select some words and press "Comment". The comment stays on them while
  others write around it.
- Make a link to read, and open it in a private window. It shows that page
  alone. Make one to comment, and comment there. End the link, and open it
  again.
- Mention Cara. The page says that Cara cannot read it, and lets you share it.
  Mention Bob, and find the page under "You were mentioned in" as Bob.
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
- Cara is a guest because `server/people.ts` says so. A sign-in of the
  runtime's reads it from the `Person` table, and can invite people by their
  address (`@invitations`).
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
