# Rich text in the browser (TypeScript)

`@superschematic/richtext` is the browser half of a `RichText` field
(#1348). It keeps a ProseMirror or Tiptap editor in step with the field's
draft, which is a tree of blocks in the row's Loro document, so several
people edit one document at once. It also renders a document to HTML with no
DOM, for a published page or a server.

```sh
npm install @superschematic/richtext loro-crdt prosemirror-commands prosemirror-history \
  prosemirror-keymap prosemirror-model prosemirror-schema-list prosemirror-state \
  prosemirror-transform prosemirror-view
```

The editor's libraries are peer dependencies, since an editor breaks when a
page holds two copies of one. Tiptap brings its own copies of the
`prosemirror-*` packages through `@tiptap/pm`: install `@tiptap/core` and
`@tiptap/pm`, and let the package manager keep one version of each.

## An editor

The `documents` table has a `RichText` field `body` in its `Collaborative`
behavior. `createCollaborativeSession` is in the generated TypeScript SDK.

```ts
import { LoroDoc } from 'loro-crdt';
import { EditorState } from 'prosemirror-state';
import { EditorView } from 'prosemirror-view';
import { bindRichText, type RichTextBinding } from '@superschematic/richtext';
import 'prosemirror-view/style/prosemirror.css';
import '@superschematic/richtext/style.css';
import { bindCollaborativeRow, createCollaborativeSession } from '@schemas/my-api-sdk';

export async function openDocument(sdk: Sdk, documentId: string, place: HTMLElement, user: { name: string }) {
  let binding: RichTextBinding | undefined;
  const session = createCollaborativeSession(bindCollaborativeRow(sdk.documents.collaborative, documentId), {
    createDoc: () => new LoroDoc(),
    onPresence: event => binding?.receivePresence(event),
    onReset: ({ doc }) => binding?.rebind(doc),
  });
  await session.connect();

  binding = bindRichText({
    doc: session.doc,
    field: 'body',
    user,
    sendPresence: state => session.sendPresence(state),
  });
  const view = new EditorView(place, {
    state: EditorState.create({ doc: binding.document(), plugins: binding.plugins() }),
  });

  return () => {
    view.destroy();
    binding?.destroy();
    session.disconnect();
  };
}
```

Make the binding after `connect`, which replaces `session.doc`. After a
second `connect`, call `binding.rebind(session.doc)`. The session calls
`onReset` when the server refuses an update or the draft is discarded, and
the editor then draws the server's document. An edit the server refused is
gone.

A binding serves one editor. Two editors on one page have a binding each,
and may share a session.

### Tiptap

`richTextExtensions(binding)` is every extension the editor needs: the nodes,
the marks, the keys, undo and the binding.

```ts
import { Editor } from '@tiptap/core';
import { richTextExtensions } from '@superschematic/richtext/tiptap';

const editor = new Editor({ element: place, extensions: richTextExtensions(binding) });
```

They stand in for StarterKit, whose blocks may not be empty. Add extensions
that show things, such as a menu or a placeholder. Leave out any that edit
the document on their own, such as `TrailingNode` and `UniqueID`, and any
second history. The editor opens on the draft, so it takes no `content`.

### A project's own blocks

A field that lists blocks (`blocks: [InvoiceCard]`) has them in its JSON
Schema under `x-rich-text`. Give the binding that value:

```ts
bindRichText({ doc: session.doc, field: 'body', spec: DocumentJsonSchema.properties.body['x-rich-text'] });
```

Each block is a node of its class's name, with its attributes. Until the
project draws it, with a ProseMirror node view or a Tiptap extension over
the same name, a block shows its name. So does a mention show `@`, since a
document holds a row's table and key and not its title.

## Tables, and blocks side by side

The edits are ProseMirror commands of the package, and commands of the
Tiptap editor by the same names:

```ts
import { addRowAfter, insertTable } from '@superschematic/richtext';

insertTable({ rows: 3, columns: 4, headerRow: true })(view.state, view.dispatch);
addRowAfter(view.state, view.dispatch);
// In Tiptap:
editor.chain().focus().insertTable({ columns: 4 }).run();
editor.commands.setColumnAlign('right');
```

| Commands | What they do |
|----------|--------------|
| `insertTable(size?)` | An empty table, 3 by 3 with a header row unless `size` says otherwise |
| `addRowBefore`, `addRowAfter`, `addColumnBefore`, `addColumnAfter` | An empty row or column beside the selected cells |
| `deleteRow`, `deleteColumn`, `deleteTable` | The rows or the columns of the selected cells, or the whole table |
| `moveRowUp`, `moveRowDown`, `moveColumnLeft`, `moveColumnRight` | Move the selected rows or columns by one |
| `toggleHeaderRow`, `toggleHeaderColumn` | Make the first row or column headers, or plain cells again |
| `setColumnAlign(align)`, `setColumnWidth(pixels)` | `'left'`, `'center'` or `'right'`, and a width of 1 to 10000. `null` takes either away |
| `goToNextCell`, `goToPreviousCell`, `goToCellBelow` | What Tab, Shift-Tab and Enter do |
| `insertColumns(count?)` | 2 to 12 empty columns side by side |
| `addSideColumn`, `removeSideColumn`, `unwrapColumns` | One column more, one less with its blocks kept, or none, with every block kept |

A command answers false where it has no place, as any ProseMirror command
does, so a menu can grey it out.

A selection from one cell to another is a `CellSelection`, the rectangle
between the two. Deleting it or typing over it empties the cells and keeps
the grid. Copied cells paste into other cells from the first selected one
on, with more rows and columns where the table ends too soon, and into a
spreadsheet. A table from a web page, a spreadsheet or a word processor
becomes a full grid: a merged cell is one cell and empty ones, and the
blocks in a cell are its lines.

No edit leaves a row short. When one person adds a row while another adds a
column, the cell where they meet is there, and empty.

`style.css` draws the lines of a table and puts columns side by side. Below
40rem the columns stand one under the other.

## What it does

| What | How |
|------|-----|
| An edit | Written to the draft as the smallest edit, and committed at once. A session sends it |
| A change from the server | Drawn as the smallest change to the editor. The cursor, the selection and a word being composed stay, and nothing is written |
| A block that is deleted | Emptied and marked in the draft, never removed, so what another person adds to it meanwhile still shows |
| Undo | One's own last hundred edits. What others wrote stays |
| A paste | Only the field's nodes, attributes and marks come in, and only urls a document may hold: `http`, `https`, a path from the site's root, and for a link `mailto` and a fragment |
| Markdown typed | `# `, `- `, `1. `, `[ ] `, `> `, <code>\`\`\`ts</code> and `---` start a block; `**`, `*`, `~~` and <code>\`</code> around words mark them, and `[words](url)` makes a link. `\|\|\| ` makes a table. One undo gives the characters back. `shortcuts: false`, of `plugins` and of `richTextExtensions`, turns it off |
| Keys | Enter, Backspace, Tab and Shift-Tab in lists; in a table, Tab and Shift-Tab to the next cell and the one before, with a new row after the last, Enter to the cell below, and the arrows; Shift-Enter; Mod-B, I, U and E, Mod-Shift-S; Mod-Z, and Mod-Shift-Z or Mod-Y |

On a page of 3000 blocks a keystroke costs under 0.1 ms beyond
ProseMirror's own work, and Enter about 1.2 ms. In a table of 300 rows and
10 columns a keystroke costs as little, a new row about 1 ms and a new
column about 30 ms (`bun run bench`).

Some limits:

- An edit you made in a block, a row or a column that another person has
  moved since cannot be undone. Neither can a table, a row or a column you
  added, once another person has written in it.
- What another person types in the middle of words you typed goes with them
  when you undo those words. So does what they wrote in a block you pasted
  or dragged.
- A cell holds text, mentions and line breaks, and no lists, images or
  merged cells. A table has at most 64 columns. An image put into a cell
  goes after the table.
- A column's width is set by the command. There is no handle to drag.
- A cursor in an empty cell that nobody has written in is not shown to
  others. A comment's phrase stays within one row, or covers whole rows.
- When one person cuts a block and pastes it elsewhere, what another types
  in it between the two stays, beside the pasted text. Dragging moves the
  block at once.
- Text that another person types right beside a word you are composing with
  an input method ends the composition, and the word may show twice. This
  is so in any editor over ProseMirror.

## People and comments

`binding.people()` lists the others with a cursor in the document, and
`binding.onPeople(listener)` tells when that changes. A cursor's name and
color come from the other person's browser. Do not take them as proof of
who it is.

A comment hangs on a phrase by the `annotate` operation, which a person who
may comment and not edit can call. `selectedPhrase()` reads the selection as
it takes it:

```ts
const phrase = binding.selectedPhrase(); // { from: { block, offset }, to: { block, offset }, quote }
if (phrase) await sdk.documents.collaborative.annotate(documentId, { field: 'body', thread: threadId, ...phrase });
```

Offsets count Unicode code points, and a mention or a line break is one.
`commentRanges(view.state.doc)` lists the phrases under comments,
`{ thread, from, to, text }` in the editor's positions, for a sidebar. A
phrase under a comment is a `span[data-comment]` with the thread's id.

## A document as HTML

`@superschematic/richtext/render` imports neither ProseMirror nor Loro. It
runs on a server, in a Worker or at build time.

```ts
import { html, referencedRows, renderRichText, safeUrl } from '@superschematic/richtext/render';

const rows = await loadTitles(referencedRows(page.body, spec), reader); // as this reader may see them
const body = renderRichText(page.body, {
  spec,
  row: ({ table, key }) => rows.get(`${table}/${key}`) ?? null, // { title, url }
  attachment: id => `/files/${id}`,
  blocks: {
    InvoiceCard: ({ attrs }) => html`<a class="invoice" href="${safeUrl(`/invoices/${attrs['invoice']}`)}">Invoice</a>`,
  },
});
```

The result is safe to put in a page whatever the document holds: every
value is escaped, every url is checked, those of `row` and `attachment`
too, and a node nobody knows gives its text. For a row that `row` answers
null for, a mention shows `unavailable` (nothing by default) and a row link
its text, and the key is in neither. Comments are left out unless `comments`
is true.

A table is a `<table>` with a `<thead>` for a header row, `scope` on its
headers, and a `<colgroup>` where a column has a width. Columns side by side
need `style.css` on the page, and stand one under the other without it.

A block's renderer returns `html`, which escapes what is put in it. A plain
string is taken as text.

## Another editor's documents

`@superschematic/richtext/adopt` makes a document of what another
ProseMirror or Tiptap editor wrote, to move its rows into a `RichText`
field. It needs no DOM, no editor and no Loro.

```ts
import { fromLoroProseMirror, fromProseMirror } from '@superschematic/richtext/adopt';

const body = fromProseMirror(row.content, PageViewBodyRichText); // the editor's JSON
const draft = fromLoroProseMirror(doc.getMap('doc'), PageViewBodyRichText); // a loro-prosemirror draft
```

The result passes the field's validator whatever went in, and no text is
lost. Names are read in either spelling (`bulletList` or `bullet_list`,
`bold` or `strong`). A node, a mark or an attribute that a document does not
have is left out, and what the node held stays. The guide lists
[what changes](https://github.com/parable-work/superschematic/blob/main/docs/src/content/docs/guides/rich-text.md#from-another-editor).

## Tests

```sh
bun run test          # under Bun, and a smoke under Node
bun run test:browser  # two editors in Chromium, with an input method
bun run bench         # what an edit costs on a page of 3000 blocks
bun test/random.ts all offline 200 1 40  # 200 pages of 40 random edits, from seed 1
bun test/random.ts grid online 200 1 40  # the same in tables
```

The random edits come in mixes. `text` and `blocks` take nothing out on
purpose, and `all` does. `grid` and `cuts` are the same two in tables.

`test:browser` takes the Chromium that `RICHTEXT_BROWSER` names, or one
Playwright has installed: `bunx playwright-core install chromium-headless-shell`.
CI runs it too.
