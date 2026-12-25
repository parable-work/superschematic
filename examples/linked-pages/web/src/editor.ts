// One page open in an editor: a session of its draft, the binding that keeps
// the editor and the draft in step, and what a person does beyond typing.
import { Editor, Extension } from '@tiptap/core';
import { Plugin } from '@tiptap/pm/state';
import { LoroDoc } from 'loro-crdt';
import { bindRichText, type RichTextBinding } from '@superschematic/richtext';
import { richTextExtensions } from '@superschematic/richtext/tiptap';
import { bindCollaborativeRow, createCollaborativeSession } from '@schemas/wiki-api-sdk';
import { PageViewBodyRichText } from '@schemas/wiki-api-types/validators';
import { personOf } from '../../server/people.ts';
import type { Wiki } from './wiki.ts';

export interface OpenPageOptions {
  readonly wiki: Wiki;
  readonly id: string;
  readonly place: HTMLElement;
  /** Whether this person may write the page, and not only read it. True unless set. */
  readonly editable?: boolean;
  /** A link or a card of another page was clicked. */
  readonly onOpen?: (id: string) => void;
  /** The document changed, by whoever's edit. */
  readonly onChange?: () => void;
  /** This person mentioned people who may not read the page. */
  readonly onUnread?: () => void;
  /** The page can no longer be read, since someone deleted it or took it back. */
  readonly onGone?: () => void;
}

export async function openPage({ wiki, id, place, editable = true, onOpen, onChange, onUnread, onGone }: OpenPageOptions) {
  let binding: RichTextBinding | undefined;
  let closed = false;
  const draft = wiki.sdk.page.collaborative;
  const row = {
    ...bindCollaborativeRow(draft, id),
    // The answer of an edit names the people it mentions who may not read the page.
    async applyUpdate(update: Parameters<typeof draft.applyUpdate>[1]) {
      const done = await draft.applyUpdate(id, update);
      if (done.mentionsUnread?.length) onUnread?.();
      return done as never;
    },
  };
  const session = createCollaborativeSession(row, {
    createDoc: () => new LoroDoc(),
    onPresence: event => binding?.receivePresence(event),
    onReset: ({ doc }) => binding?.rebind(doc),
    // A session closed by nobody here is one the server ended.
    onStateChange: ({ status }) => {
      if (status !== 'closed' || closed) return;
      closed = true;
      onGone?.();
    },
  });
  await session.connect();

  // The binding is made once the session has connected, which gives it the
  // server's document.
  const bound = bindRichText({
    doc: session.doc,
    field: 'body',
    spec: PageViewBodyRichText['x-rich-text'],
    user: { name: wiki.person?.name ?? 'Someone' },
    ...(editable ? { sendPresence: state => session.sendPresence(state) } : {}),
  });
  binding = bound;
  const editor = new Editor({ element: place, editable, extensions: [...richTextExtensions(bound), linkedPages(wiki, onOpen)], onUpdate: () => onChange?.() });

  const close = (): void => {
    closed = true;
    editor.destroy();
    bound.destroy();
    session.disconnect();
  };
  return { wiki, id, editor, binding: bound, session, close };
}

export type OpenPage = Awaited<ReturnType<typeof openPage>>;

/** Links the selected words to a page, or writes a mention of it where the cursor is. */
export function linkTo({ editor }: OpenPage, page: string): void {
  const row = { table: 'Page', key: page };
  if (editor.state.selection.empty) editor.chain().focus().insertContent({ type: 'mention', attrs: row }).run();
  else editor.chain().focus().setMark('rowLink', row).run();
}

/** Mentions a person where the cursor is. They hear of it if they may read the page. */
export function mention({ editor }: OpenPage, person: string): void {
  editor.chain().focus().insertContent({ type: 'mention', attrs: { table: 'Person', key: person } }).run();
}

/** Puts a card of a page below the block the cursor is in. */
export function addCard({ editor }: OpenPage, page: string, note?: string): void {
  const { $to } = editor.state.selection;
  const below = $to.depth ? $to.after(1) : $to.pos;
  const card = { type: 'PageCard', attrs: { page, ...(note ? { note } : {}) } };
  editor.chain().focus().insertContentAt(below, card).run();
}

/** Comments on the selected words: a message, and a mark that hangs its thread on them. */
export async function commentOn({ wiki, id, binding }: OpenPage, body: string): Promise<string | undefined> {
  const phrase = binding.selectedPhrase();
  if (!phrase) return undefined;
  const message = await wiki.sdk.page.comments.post(id, { body });
  const thread = String(message.id);
  await wiki.sdk.page.collaborative.annotate(id, { field: 'body', thread, ...phrase });
  return thread;
}

/** Resolves a thread, which its author may, and takes its mark off the words. */
export async function resolveThread({ wiki, id }: OpenPage, thread: string): Promise<void> {
  await wiki.sdk.page.comments.resolve(id, { thread: Number(thread) });
  await wiki.sdk.page.collaborative.removeAnnotation(id, { field: 'body', thread });
}

/**
 * Draws what a document holds only the id of. A mention shows its page's
 * title or its person's name, and a PageCard its page's title and note, and a click on either, or
 * on linked words, opens the page.
 */
function linkedPages(wiki: Wiki, onOpen?: (id: string) => void): Extension {
  const show = (element: HTMLElement, id: string) => {
    element.textContent = '…';
    void wiki.title(id).then(title => (element.textContent = title));
  };
  return Extension.create({
    name: 'linkedPages',
    addProseMirrorPlugins: () => [
      new Plugin({
        props: {
          nodeViews: {
            mention: node => {
              const dom = document.createElement('a');
              dom.className = 'mention';
              const person = node.attrs['table'] === 'Person' ? personOf(node.attrs['key']) : undefined;
              if (person) dom.textContent = person.name;
              else show(dom, String(node.attrs['key']));
              return { dom };
            },
            PageCard: node => {
              const dom = document.createElement('div');
              dom.className = 'page-card';
              const title = document.createElement('strong');
              show(title, String(node.attrs['page']));
              dom.append(title, String(node.attrs['note'] ?? ''));
              return { dom };
            },
          },
          handleClickOn: (_view, _pos, node) => {
            if (node.attrs['table'] === 'Person') return false;
            const id = node.type.name === 'mention' ? node.attrs['key'] : node.type.name === 'PageCard' ? node.attrs['page'] : undefined;
            if (id === undefined) return false;
            onOpen?.(String(id));
            return true;
          },
          handleClick: (view, pos) => {
            const link = view.state.doc.resolve(pos).marks().find(mark => mark.type.name === 'rowLink');
            if (!link) return false;
            onOpen?.(String(link.attrs['key']));
            return true;
          },
        },
      }),
    ],
  });
}
